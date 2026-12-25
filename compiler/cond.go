package compiler

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"github.com/thiremani/pluto/ast"
	"tinygo.org/x/go-llvm"
)

// condTemp holds a pre-compiled operand and its source expression, used to
// free heap temporaries that a skipped or false path leaves unconsumed.
type condTemp struct {
	expr ast.Expression
	syms []*Symbol
}

// compileGate lowers a value-position condition expression to its i1 gate: the
// conjunction of the checks it contains, true when it has none (a read its loop
// proved in bounds). A condition is just a value-position
// expression we ask "did it yield?" of — comparisons yield their LHS and chain, so
// `i > 2 < 8` gates on `i > 2 AND i < 8`, and a read yields where its index is in
// bounds. The retained values drive the gate but are not a result, so they are
// freed here (a heap LHS computed only to test a gate must not leak).
func (c *Compiler) compileGate(expr ast.Expression) llvm.Value {
	// The gate is the conjunction of the per-slot conditions the tested side
	// returns: for comparisons "did every cell hold", for an || "did every slot
	// yield" — a > 2 || b > 3 gates on a>2 OR b>3, which IS its yield flag —
	// and for a read, evaluated as a leaf, its in-bounds bit.
	c.pushCondLHSFrame()
	defer c.popCondLHSFrame()
	if gate := c.foldSlotConds(c.runTestedSide(expr, nil)); !gate.IsNil() {
		return gate
	}
	return llvm.ConstInt(c.Context.Int1Type(), 1, false)
}

// andGates short-circuits the i1 gates of a statement's condition list ("did
// every condition yield?"). Bounds-guard folding is the caller's concern.
func (c *Compiler) andGates(exprs []ast.Expression) llvm.Value {
	if len(exprs) == 0 {
		return llvm.Value{}
	}
	cond := c.compileGate(exprs[0])
	for _, expr := range exprs[1:] {
		cond = c.compileShortCircuitAnd(cond, func() llvm.Value {
			return c.compileGate(expr)
		}, "stmt_and")
	}
	return cond
}

// evalConditions ANDs the i1 gates of a list of condition expressions and folds
// in the bounds-guard check. The caller must pushBoundsGuard before and
// popBoundsGuard after.
func (c *Compiler) evalConditions(exprs []ast.Expression, guardPtr llvm.Value) llvm.Value {
	cond := c.andGates(exprs)

	if c.stmtBoundsUsed() {
		boundsOK := c.createLoad(guardPtr, Int{Width: 1}, "cond_bounds_ok")
		cond = c.builder.CreateAnd(cond, boundsOK, "and_cond_bounds")
	}
	return cond
}

func (c *Compiler) compileConditions(stmt *ast.LetStatement) (cond llvm.Value, hasConditions bool) {
	if len(stmt.Condition) == 0 {
		hasConditions = false
		return
	}

	guardPtr := c.pushBoundsGuard("cond_bounds_guard")
	defer c.popBoundsGuard()

	hasConditions = true
	cond = c.evalConditions(stmt.Condition, guardPtr)
	return
}

// collectPromotableCallArgIdentifiers walks an expression and records bare
// identifier call arguments that lower indirectly. lowerCallArgs would promote
// those identifiers to memory where the call runs, so compileStatement
// promotes them before the statement branches.
func (c *Compiler) collectPromotableCallArgIdentifiers(expr ast.Expression, out map[string]struct{}) {
	if ce, ok := expr.(*ast.CallExpression); ok {
		c.addPromotableArgs(ce, out)
	}
	for _, child := range ast.ExprChildren(expr) {
		c.collectPromotableCallArgIdentifiers(child, out)
	}
}

func (c *Compiler) addPromotableArgs(ce *ast.CallExpression, out map[string]struct{}) {
	info := c.ExprCache[key(c.FuncNameMangled, ce)]
	if info == nil {
		return
	}

	paramTypes := c.inferCallParamTypes(info)
	mangled := Mangle(c.MangledPath, ce.Function.Value, paramTypes)
	fnInfo := c.FuncCache[mangled]
	if fnInfo == nil {
		return
	}

	// A multi-valued argument fills several parameter positions, so the
	// parameter an identifier binds to is found by expanded position.
	abi := classifyFuncABI(paramTypes, fnInfo.Sig.OutTypes)
	position := 0
	for _, arg := range ce.Arguments {
		if ident, ok := arg.(*ast.Identifier); ok && abi.Params[position].Mode == ABIParamIndirect {
			out[ident.Value] = struct{}{}
		}
		position += len(c.ExprCache[key(c.FuncNameMangled, arg)].OutTypes)
	}
}

func (c *Compiler) collectOutTypes(stmt *ast.LetStatement) []Type {
	outTypes := []Type{}
	for _, expr := range stmt.Value {
		info := c.ExprCache[key(c.FuncNameMangled, expr)]
		outTypes = append(outTypes, info.OutTypes...)
	}
	return outTypes
}

// resolveDestSeed returns the current destination value when it already exists
// in scope, or the type zero value for a fresh destination.
func (c *Compiler) resolveDestSeed(ident *ast.Identifier, outType Type) *Symbol {
	existing, ok := Get(c.Scopes, ident.Value)
	if !ok {
		return c.makeZeroValue(outType)
	}
	return c.derefIfPointer(existing, ident.Value+"_cond_seed")
}

// OutputSlot bundles a conditional assignment's three parallel facts: the real
// destination, the borrowed temp slot its value is staged in, and the resolved
// slot type. Threading one []OutputSlot instead of three lockstep slices keeps
// dest/temp/outType aligned and turns sub-range slicing into a single
// expression. The temp name embeds a unique counter, so the dest-to-temp
// binding is established once at creation and carried, never recomputed.
type OutputSlot struct {
	dest    *ast.Identifier
	temp    *ast.Identifier
	outType Type
}

// slotAssignIdents returns the temp slots each value is written into and the
// real destinations that own move/copy and old-value cleanup — the write and
// ownership identifiers compileAssignments/newExprAssign consume, in that order.
func slotAssignIdents(slots []OutputSlot) (temps, dests []*ast.Identifier) {
	temps = make([]*ast.Identifier, len(slots))
	dests = make([]*ast.Identifier, len(slots))
	for i, s := range slots {
		temps[i] = s.temp
		dests[i] = s.dest
	}
	return temps, dests
}

func slotTempStrings(slots []OutputSlot) []string {
	names := make([]string, len(slots))
	for i, s := range slots {
		names[i] = s.temp.Value
	}
	return names
}

func (c *Compiler) createConditionalTempOutputs(stmt *ast.LetStatement) []OutputSlot {
	outTypes := c.resolvedDestTypes(stmt.Name, c.collectOutTypes(stmt))
	return c.createConditionalTempOutputsFor(stmt.Name, outTypes)
}

func (c *Compiler) createConditionalTempOutputsFor(dest []*ast.Identifier, outTypes []Type) []OutputSlot {
	slots := make([]OutputSlot, len(dest))
	for i, ident := range dest {
		tempIdent := freshCompilerIdentifier(cPrefix, "cond_"+ident.Value, &c.tmpCounter)
		tempName := tempIdent.Value

		ptr := c.createEntryBlockAlloca(c.mapToLLVMType(outTypes[i]), tempName+".mem")
		tempSym := &Symbol{
			Val:      ptr,
			Type:     Ptr{Elem: outTypes[i]},
			Borrowed: true,
		}
		_, exists := Get(c.Scopes, ident.Value)
		seed := c.resolveDestSeed(ident, outTypes[i])
		// The conditional slot owns its seed independently. Otherwise an
		// early RHS overwrite can free the real pre-statement destination
		// before a later sibling RHS has read it.
		// A fresh zero seed is already owned and must not be copied again.
		if exists {
			seed = c.deepCopyIfNeeded(seed)
		}
		c.storeSymbolToSlot(tempSym, seed, outTypes[i], tempName+"_seed")

		// Temporary conditional outputs are borrowed so scope cleanup does not free
		// values that are transferred to real destinations in the merge block.
		Put(c.Scopes, tempName, tempSym)
		c.bindSyntheticDestination(tempName, ident.Value)
		slots[i] = OutputSlot{dest: ident, temp: tempIdent, outType: outTypes[i]}
	}
	return slots
}

func (c *Compiler) commitConditionalOutputs(slots []OutputSlot) {
	for _, s := range slots {
		tempSym, _ := Get(c.Scopes, s.temp.Value)

		finalType := s.outType
		finalVal := c.createLoad(tempSym.Val, finalType, s.dest.Value+"_cond_final")
		finalSym := &Symbol{
			Val:  finalVal,
			Type: finalType,
		}

		// A blank slot binds nothing. The temp owns whatever it holds — the
		// stored value on the admitted path, its own seed otherwise — so the
		// shared discard path releases it here rather than leaking it with the temp.
		if isDiscard(s.dest) {
			c.drop(slotAssign{dest: s.dest, value: finalSym})
			continue
		}

		oldSym, exists := Get(c.Scopes, s.dest.Value)
		if !exists {
			Put(c.Scopes, s.dest.Value, finalSym)
			continue
		}
		oldValue := c.derefIfPointer(oldSym, s.dest.Value+"_cond_old")

		if _, ok := oldSym.Type.(Ptr); ok {
			c.storeSymbolToSlot(oldSym, finalSym, oldSym.Type.(Ptr).Elem, s.dest.Value+"_cond_commit")

			// Keep pointer element type in sync (important for string ownership flags).
			updated := GetCopy(oldSym)
			updated.Type = Ptr{Elem: finalType}
			// oldSym came from Get above and nothing since touched the scope stack, so
			// SetExisting always finds the binding — and it must update it in its own
			// scope (which may be an outer block), not shadow it via Put in the current.
			SetExisting(c.Scopes, s.dest.Value, updated)
			if !c.skipBorrowedOldValueFree(oldValue) {
				c.freeSymbolValue(oldValue, s.dest.Value+"_cond_old")
			}
			continue
		}

		// Non-pointer symbols are replaced directly.
		Put(c.Scopes, s.dest.Value, finalSym)
		if !c.skipBorrowedOldValueFree(oldValue) {
			c.freeSymbolValue(oldValue, s.dest.Value+"_cond_old")
		}
	}
}

// aliasCondDests maps existing destination names to conditional temp slots so
// RHS reads during IF-branch assignment see the latest temp writes.
func (c *Compiler) aliasCondDests(slots []OutputSlot) map[string]*Symbol {
	aliases := make(map[string]*Symbol, len(slots))
	for _, s := range slots {
		oldSym, exists := Get(c.Scopes, s.dest.Value)
		if !exists {
			continue
		}
		tempSym, ok := Get(c.Scopes, s.temp.Value)
		if !ok {
			continue
		}
		c.recordStagedSlot(tempSym)
		aliases[s.dest.Value] = oldSym
		SetExisting(c.Scopes, s.dest.Value, tempSym)
	}
	return aliases
}

func (c *Compiler) restoreCondDests(aliases map[string]*Symbol) {
	for name, oldSym := range aliases {
		SetExisting(c.Scopes, name, oldSym)
	}
}

// compileCondAssignments wraps compileAssignments for conditional lowering.
// Existing destination names are temporarily aliased to temp slots so
// self-referential RHS expressions read/write the same evolving slot.
func (c *Compiler) compileCondAssignments(slots []OutputSlot, exprs []ast.Expression) {
	aliases := c.aliasCondDests(slots)
	temps, dests := slotAssignIdents(slots)
	c.compileAssignments(temps, dests, exprs)
	c.restoreCondDests(aliases)
}

// compileCondExprAssigns compiles staged RHS expressions with destinations
// aliased to their temp slots. Bounds bits stay nil: the caller's guard
// (cond_value_guard) owns skip/commit for the whole staged group.
func (c *Compiler) compileCondExprAssigns(slots []OutputSlot, exprs []ast.Expression) []exprAssign {
	aliases := c.aliasCondDests(slots)
	defer c.restoreCondDests(aliases)

	temps, dests := slotAssignIdents(slots)
	oldValues := c.captureOldValues(temps)
	assigns := make([]exprAssign, 0, len(exprs))
	i := 0
	for _, expr := range exprs {
		res := c.compileExpression(expr, temps[i:])
		assigns = append(assigns, c.newExprAssign(expr, llvm.Value{}, res, temps[i:], dests[i:], oldValues[i:]))
		i += len(res)
	}
	return assigns
}

func (c *Compiler) compileCondAssignmentsWithGuard(slots []OutputSlot, exprs []ast.Expression, guardPtr llvm.Value) {
	assigns := c.compileCondExprAssigns(slots, exprs)
	c.finishAssignmentsWithGuard(assigns, guardPtr)
}

func (c *Compiler) createStageTempOutputsFor(commit []OutputSlot) []OutputSlot {
	stage := make([]OutputSlot, len(commit))
	for i, cs := range commit {
		outType := cs.outType

		tempIdent := freshCompilerIdentifier(cPrefix, "cond_stage_"+cs.dest.Value, &c.tmpCounter)
		tempName := tempIdent.Value

		ptr := c.createEntryBlockAlloca(c.mapToLLVMType(outType), tempName+".mem")
		stageTempSym := &Symbol{
			Val:      ptr,
			Type:     Ptr{Elem: outType},
			Borrowed: true,
		}
		// Seed each iteration's private stage slot from the commit temp's current
		// running value, so a local skip keeps the value carried across iterations.
		seed := c.resolveDestSeed(cs.temp, outType)
		seed = c.deepCopyIfNeeded(seed)
		c.storeSymbolToSlot(stageTempSym, seed, outType, tempName+"_seed")
		Put(c.Scopes, tempName, stageTempSym)
		c.bindSyntheticDestination(tempName, cs.dest.Value)
		stage[i] = OutputSlot{dest: cs.dest, temp: tempIdent, outType: outType}
	}
	return stage
}

func (c *Compiler) commitStageTempOutputs(commit []OutputSlot, stage []OutputSlot) {
	for i := range stage {
		stageSym, _ := Get(c.Scopes, stage[i].temp.Value)
		stagedValue := c.derefIfPointer(stageSym, stage[i].temp.Value+"_stage_final")
		c.commitSlotValue(commit[i].temp, stagedValue)
	}
}

func (c *Compiler) stageCondRangedExpr(expr ast.Expression, stage []OutputSlot) {
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	// With every range bound, lowering reads the solver's rewrite, so the
	// extraction below must key that tree's nodes, not the source's.
	expr = c.compileTreeFor(expr)
	stageAliases := c.aliasCondDests(stage)
	defer c.restoreCondDests(stageAliases)

	compileStageAssign := func() {
		guardPtr := c.pushBoundsGuard("cond_value_guard")
		defer c.popBoundsGuard()

		c.compileCondAssignmentsWithGuard(stage, []ast.Expression{expr}, guardPtr)
	}

	c.withLoopNestVersioned(info.Ranges, []ast.Expression{expr}, func() {
		// Iterators bound by this loop leave no pending ranges, so a per-slot
		// value expression commits slot-by-slot here too — a ranged statement
		// condition must not change the value's per-slot semantics.
		if c.perSlotCommittable(expr, info) {
			c.compilePerSlotAssign(expr, info, stage, llvm.Value{})
			return
		}
		if c.hasCondExprInTree(expr) {
			c.compileCondExprValue(expr, compileStageAssign)
			return
		}

		compileStageAssign()
	})
}

// stageCondRangedAssignments stages every RHS into a fresh per-iteration stage
// temp and returns the stage slots flat, aligned 1:1 with commit. The outer
// alias resolves destination reads to commit temps (this iteration's running
// values) throughout staging; stageCondRangedExpr adds an inner alias to each
// expression's own stage temp for self-referential reads/writes. No stage folds
// into a commit temp until commitCondRangedStages, so sibling RHS expressions
// read the iteration-start values.
func (c *Compiler) stageCondRangedAssignments(assignExprs []ast.Expression, commit []OutputSlot) []OutputSlot {
	stage := make([]OutputSlot, 0, len(commit))
	assignTargetIdx := 0

	allAliases := c.aliasCondDests(commit)
	defer c.restoreCondDests(allAliases)

	for _, expr := range assignExprs {
		info := c.ExprCache[key(c.FuncNameMangled, expr)]
		numOutputs := len(info.OutTypes)
		exprStage := c.createStageTempOutputsFor(commit[assignTargetIdx : assignTargetIdx+numOutputs])

		c.stageCondRangedExpr(expr, exprStage)
		stage = append(stage, exprStage...)
		assignTargetIdx += numOutputs
	}

	return stage
}

// commitCondRangedStages folds every staged value back into its commit temp
// (flat, 1:1 with commit) once all RHS expressions have been staged, then drops
// the stage temps from scope.
func (c *Compiler) commitCondRangedStages(commit, stage []OutputSlot) {
	c.commitStageTempOutputs(commit, stage)
	DeleteBulk(c.Scopes, slotTempStrings(stage))
}

// compileCondStatement lowers:
//
//	name = cond value
//
// to:
//
// 1. Allocate per-output temp slots seeded with current destination value (or zero for new vars)
// 2. IF branch: alias existing destination names to temp slots, then compile assignment
// 3. ELSE branch: no-op (seed values already represent the else result)
// 4. Merge: commit temp slot values to real destinations once
func (c *Compiler) compileCondStatement(stmt *ast.LetStatement, cond llvm.Value) {
	slots := c.createConditionalTempOutputs(stmt)

	ifBlock, contBlock := c.createIfCont(cond, "if", "continue")

	c.builder.SetInsertPointAtEnd(ifBlock)
	c.compileCondAssignments(slots, stmt.Value)
	c.builder.CreateBr(contBlock)

	c.builder.SetInsertPointAtEnd(contBlock)
	c.commitConditionalOutputs(slots)
	DeleteBulk(c.Scopes, slotTempStrings(slots))
}

// valuesHaveCondExpr returns true if any value expression contains an
// embedded cond-expr (scalar comparison in value position).
func (c *Compiler) valuesHaveCondExpr(values []ast.Expression) bool {
	for _, expr := range values {
		if c.hasCondExprInTree(expr) {
			return true
		}
	}
	return false
}

// hasCondExprInTree returns true if any node in the expression tree has
// conditional value lowering.
func (c *Compiler) hasCondExprInTree(expr ast.Expression) bool {
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	if info != nil && info.HasCondExpr() {
		return true
	}
	for _, child := range ast.ExprChildren(expr) {
		if c.hasCondExprInTree(child) {
			return true
		}
	}
	return false
}

// andConds ANDs two i1 conditions where either may be nil (unconditional).
func (c *Compiler) andConds(a, b llvm.Value, name string) llvm.Value {
	if a.IsNil() {
		return b
	}
	if b.IsNil() {
		return a
	}
	return c.builder.CreateAnd(a, b, name)
}

// foldSlotConds ANDs all per-slot conditions into a single gate. Returns nil
// when every slot is unconditional.
func (c *Compiler) foldSlotConds(conds []llvm.Value) llvm.Value {
	var cond llvm.Value
	for _, sc := range conds {
		cond = c.andConds(cond, sc, "and_slots")
	}
	return cond
}

// slotAt picks an operand's entry for result slot i: a single slot repeats to
// every result slot, and several pair with the result's by position.
func slotAt[T any](slots []T, i int) T {
	if len(slots) == 1 {
		return slots[0]
	}
	return slots[i]
}

// slotCondAt picks slot i's condition from an operand's conditions; a
// condition-free operand has none, so the slot always yields.
func slotCondAt(conds []llvm.Value, i int) llvm.Value {
	if len(conds) == 0 {
		return llvm.Value{}
	}
	return slotAt(conds, i)
}

// andOperandConds ANDs a slot-aligned operator's operand conditions into its
// n slots, slot by slot. The solver gives each operand one slot or n, so an
// operand's conditions are absent, single or one per slot.
func (c *Compiler) andOperandConds(operandConds [][]llvm.Value, n int, name string) []llvm.Value {
	conds := make([]llvm.Value, n)
	for _, opConds := range operandConds {
		for i := range conds {
			conds[i] = c.andConds(conds[i], slotCondAt(opConds, i), fmt.Sprintf("%s_%d", name, i))
		}
	}
	return conds
}

// broadcastConds spreads one condition over n slots (all nil when cond is nil).
func broadcastConds(cond llvm.Value, n int) []llvm.Value {
	conds := make([]llvm.Value, n)
	if cond.IsNil() {
		return conds
	}
	for i := range conds {
		conds[i] = cond
	}
	return conds
}

// extractSlotConds evaluates the value-position comparisons in expr and
// returns per-slot conditions aligned to expr's output slots — a nil entry
// (or an empty slice, for condition-free subtrees whose arity is not cached)
// means the slot always yields. Comparison LHS values and array masks are
// stashed in the condLHS frame for substitution during later value
// compilation; retained operand temporaries are appended to temps.
//
// Conditions merge along dataflow. A slot-aligned operator combines its
// operands' conditions slot-wise, so each slot of Pair > Pair < Pair or
// (Pair > Pair) + Pair(0, 0) carries only its own comparisons. Any other node
// (call, index, range, ...) produces its slots together from all of its
// children, so their conditions AND into every output slot — for a
// single-output expression that is exactly the old single gate.
//
// needed is the slots expr's context still needs, as prepareSpine takes it.
func (c *Compiler) extractSlotConds(expr ast.Expression, needed []llvm.Value, temps []condTemp) ([]llvm.Value, []condTemp) {
	info := c.ExprCache[key(c.FuncNameMangled, expr)]

	// An iterated range literal resolves its bounds where its range is built
	// (rangeLiteralValue), so they are no condition of the value around it.
	if _, ok := expr.(*ast.RangeLiteral); ok {
		if _, iterated := info.Rewrite.(*ast.Identifier); iterated {
			return nil, temps
		}
	}

	// Array-literal cells are local-resolution boundaries: each cell resolves
	// its own condition at its own level. Statement-level extraction must stop
	// here — descending in would lift a cell's comparison into a gate over the
	// whole assignment, which keeps the old value on failure (breaking local
	// resolution) and double-evaluates the cell, leaking its heap LHS on the
	// pass-through path.
	if _, ok := expr.(*ast.ArrayLiteral); ok {
		return nil, temps
	}

	// Non-aligned nodes (calls, indexing, ranges, ...): every child feeds all
	// output slots, so each is needed whole, and child conditions AND together
	// and broadcast.
	op, isOp := expr.(ast.Operation)
	if !isOp {
		all, temps := c.extractChildConds(expr, temps)
		if all.IsNil() {
			return nil, temps
		}
		return broadcastConds(all, len(info.OutTypes)), temps
	}
	needed = c.ownNeed(info, needed)

	// A value-position || resolves per slot: slot i falls back only when slot i
	// of the left side failed to yield and the slot is needed.
	if or, ok := ast.IsLogicalOr(expr); ok && info.HasFallbackOr() {
		return c.extractFallbackOrSlots(or, info, needed, temps)
	}

	// A value-position && gates per slot: slot i yields the right side's slot i
	// only when slot i of the left side yielded and the slot is needed.
	if and, ok := ast.IsLogicalAnd(expr); ok && info.HasCondAnd() {
		return c.extractGatingAndSlots(and, info, needed, temps)
	}

	// Comparisons with ranges can be extracted only when all required iterators
	// are already bound by an outer loop (no pending ranges).
	if infix, ok := expr.(*ast.InfixExpression); ok && info.HasAnyComparison() && len(c.pendingLoopRanges(info.Ranges)) == 0 {
		return c.extractComparisonSlots(infix, info, needed, temps)
	}

	return c.extractOperandConds(op, info, needed, temps)
}

// extractOperandConds ANDs an operator's operand conditions slot-wise. Each
// operand runs under a guard of the checks before it, so a slot stops at its
// first failed check, and needs the operator's needed slots less those.
func (c *Compiler) extractOperandConds(op ast.Operation, info *ExprInfo, needed []llvm.Value, temps []condTemp) ([]llvm.Value, []condTemp) {
	c.pushBoundsGuard("operand_checks_guard")
	defer c.popBoundsGuard()

	n := len(info.OutTypes)
	var conds []llvm.Value
	for _, operand := range op.Operands() {
		var operandConds []llvm.Value
		operandConds, temps = c.extractSlotConds(operand, c.narrowNeeded(needed, conds, n), temps)
		if len(operandConds) == 0 {
			continue
		}
		conds = c.andOperandConds([][]llvm.Value{conds, operandConds}, n, "slot_and")
		c.guardOperands(op, conds)
	}
	return conds, temps
}

// extractChildConds ANDs the conditions of expr's children, each child running
// under a guard of the checks before it.
func (c *Compiler) extractChildConds(expr ast.Expression, temps []condTemp) (llvm.Value, []condTemp) {
	c.pushBoundsGuard("child_checks_guard")
	defer c.popBoundsGuard()

	var all llvm.Value
	for _, child := range ast.ExprChildren(expr) {
		var childConds []llvm.Value
		childConds, temps = c.extractSlotConds(child, nil, temps)
		all = c.andConds(all, c.foldSlotConds(childConds), "child_and")
		if !all.IsNil() {
			c.recordStmtBoundsCheck(all)
		}
	}
	return all, temps
}

// extractComparisonSlots evaluates one value-position comparison. Operands are
// compiled once (an inner comparison substitutes its retained LHS, so chains
// share one evaluation); each scalar slot yields its comparison bit ANDed with
// the operands' own conditions for that slot, and each array slot becomes an
// element-wise mask that adds no comparison condition but preserves operand
// conditions. LHS values are retained in the condLHS frame; the left operand
// is tracked as a temporary unless it is a chained comparison already tracked.
// The operands' conditions take needed as an operator's do. A slot need
// excludes still compiles below, under its false slot mark, so its work never
// stops the program.
func (c *Compiler) extractComparisonSlots(infix *ast.InfixExpression, info *ExprInfo, needed []llvm.Value, temps []condTemp) ([]llvm.Value, []condTemp) {
	checks, temps := c.extractOperandConds(infix, info, needed, temps)

	// An out-of-bounds read while evaluating an operand is a failed condition
	// on every lane the operand feeds (the read yields nothing, so nothing
	// computed from it does either).
	guardPtr := c.pushBoundsGuard("cmp_bounds_guard")
	c.guardOperands(infix, checks)
	left := c.compileExpression(infix.Left, nil)
	right := c.compileExpression(infix.Right, nil)
	var boundsOK llvm.Value
	if c.stmtBoundsUsed() {
		boundsOK = c.createLoad(guardPtr, Int{Width: 1}, "cmp_bounds_ok")
	}
	c.popBoundsGuard()

	// A single-slot side repeats to every slot.
	n := len(info.OutTypes)
	left = repeatSlots(left, n)
	giveToLastScalar(left, info)

	conds := make([]llvm.Value, n)
	lhsSyms := make([]*Symbol, n)
	for i := range n {
		operandCond := c.andConds(slotCondAt(checks, i), boundsOK, fmt.Sprintf("operand_bounds_%d", i))
		switch info.CompareModes[i] {
		case CondArray:
			// compileArrayMask handles deref internally. The mask copies the
			// elements it keeps, so an owned left operand (call result, literal,
			// inner mask) is consumed here — but a value a binding holds, a
			// named variable's or a column's, must survive.
			lhsSyms[i] = c.compileArrayMask(infix.Operator, left[i], slotAt(right, i), info.OutTypes[i])
			if _, isIdent := infix.Left.(*ast.Identifier); !isIdent {
				c.freeTemporarySymbol(left[i], "")
				left[i].Borrowed = true
			}
			conds[i] = operandCond
		default:
			lSym, cmpVal := c.compareScalars(infix.Operator, left[i], slotAt(right, i))
			conds[i] = c.andConds(operandCond, cmpVal, fmt.Sprintf("slot_cond_%d", i))
			lhsSyms[i] = lSym
			if _, isIdent := infix.Left.(*ast.Identifier); isIdent {
				// The retained value still belongs to the named binding, so a
				// later assignment must copy rather than transfer that payload.
				// Borrow a copy: compareScalars returns the scope's own *Symbol
				// for a non-pointer binding, and marking that would leave the
				// variable borrowed for life, so cleanup would never free it.
				lhsSyms[i] = GetCopy(lSym)
				lhsSyms[i].Borrowed = true
			}
		}
	}

	frame := c.requireCondLHSFrame()
	frame[key(c.FuncNameMangled, infix)] = lhsSyms

	// Track the left operand's payloads with the same symbols the frame
	// retains (the deref'd LHS; the mask's already-released source for array
	// slots), so a consumer free that marks the frame entry borrowed also
	// neutralizes this temp. Skip a chained inner comparison (a > b < c): its
	// value came from substituting that already-retained comparison, so it is
	// the SAME symbol already tracked — re-tracking would free it twice.
	if _, chained := frame[key(c.FuncNameMangled, infix.Left)]; !chained {
		trackSyms := slices.Clone(lhsSyms)
		for i := range trackSyms {
			if info.IsMask(i) {
				trackSyms[i] = left[i]
			}
		}
		temps = append(temps, condTemp{expr: infix.Left, syms: trackSyms})
	}

	// Right is comparison-only; left is retained for condLHS substitution. A
	// parenthesized comparison on the right (a > (b < c)) is released here,
	// once — recording the free marks its frame entry so the cleanups skip
	// the same payload on every later path.
	c.freeConsumedTemporary(infix.Right, right)
	return conds, temps
}

// giveToLastScalar makes the last scalar slot own a left that a comparison's
// slots share, repeated here or by the inner comparison of a chain: consumers
// free what a scalar slot retains, while a mask frees a left it owns once it has
// read it. The slots trade symbols, not marks, so temps still tracks the owner.
func giveToLastScalar(left []*Symbol, info *ExprInfo) {
	last := len(left) - 1
	for i := range left {
		if !info.IsMask(i) {
			last = i
		}
	}

	for i := last + 1; i < len(left); i++ {
		if !left[i].Borrowed && left[i].Val == left[last].Val {
			left[last], left[i] = left[i], left[last]
		}
	}
}

// guardOperands makes conds guard what op's operands run from here on, and gives
// each slot of a tuple operand its own checks.
func (c *Compiler) guardOperands(op ast.Operation, conds []llvm.Value) {
	checks := c.guardSlots(op, conds)
	for _, operand := range op.Operands() {
		c.markSlotChecks(operand, checks)
	}
}

// guardSlots makes conds a real guard on the top frame, on top of the checks
// marked on node, and returns them all: a slot that failed runs nothing more, so
// later work runs only if some slot passed.
func (c *Compiler) guardSlots(node ast.Expression, conds []llvm.Value) []llvm.Value {
	checks := c.slotChecksWith(node, conds)
	if alive := c.orSlotConds(checks, "slots_alive"); !alive.IsNil() {
		c.recordStmtBoundsCheck(alive)
	}
	return checks
}

// slotChecksWith returns the checks marked on node ANDed with conds, and leaves the
// marks as they are. Marks say which checks a slot must have passed, so they cross
// a comparison. needed says which results are wanted, so it stops at a call or an
// index, which reads every operand slot.
func (c *Compiler) slotChecksWith(node ast.Expression, conds []llvm.Value) []llvm.Value {
	marked := c.currentStmtCtx().slotChecks[key(c.FuncNameMangled, node)]
	if len(marked) == 0 {
		return conds
	}
	return c.andOperandConds([][]llvm.Value{marked, conds}, len(marked), "slot_check")
}

// markSlotChecks replaces the marks on expr and the operators under it whose slots
// line up with checks, so checks must already include what those slots answer to.
func (c *Compiler) markSlotChecks(expr ast.Expression, checks []llvm.Value) {
	op, ok := expr.(ast.Operation)
	if !ok || len(checks) < 2 || len(c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes) != len(checks) {
		return
	}

	ctx := c.currentStmtCtx()
	if ctx.slotChecks == nil {
		ctx.slotChecks = make(map[ExprKey][]llvm.Value)
	}
	ctx.slotChecks[key(c.FuncNameMangled, expr)] = checks
	for _, operand := range op.Operands() {
		c.markSlotChecks(operand, checks)
	}
}

// extractFallbackOrSlots resolves a value-position || into the shared
// extraction form: chosen values stashed in the condLHS frame under the ||
// node, yield flags returned as the slot conditions. Every result slot ends
// up owned or a freeable zero (an StrH zero is an owned heap copy, an array
// zero is null), so the slots travel as one unconditional temporary across
// both commit conventions (move-on-true vs copy-then-free).
func (c *Compiler) extractFallbackOrSlots(or *ast.InfixExpression, info *ExprInfo, needed []llvm.Value, temps []condTemp) ([]llvm.Value, []condTemp) {
	slots := c.newLogicalSlots(info.OutTypes)

	lConds := c.resolveLogicalSide(slots, or.Left, needed)

	// The solver rejects a left that cannot fail, so the fold is never nil.
	if c.foldSlotConds(lConds).IsNil() {
		panic("internal: value-position || requires a failable left operand")
	}

	// The right side evaluates at most once, as a unit, for the needed slots
	// its left side missed; its per-slot stores then fill only still-empty
	// slots.
	missed := c.narrowNeeded(needed, c.missedConds(lConds), len(slots))
	c.withCondBranch(c.orSlotConds(missed, "or_some_missed"), "or_rhs", func() {
		c.markSlotChecks(or.Right, c.slotChecksWith(or, missed))
		c.resolveLogicalSide(slots, or.Right, missed)
	}, nil)

	return c.finishLogicalSlots(slots, or, temps)
}

// extractGatingAndSlots resolves a value-position && into the shared
// extraction form: the right side's values stashed in the condLHS frame under
// the && node, per-slot yield flags returned as the slot conditions. The left
// runs as a tested condition and contributes only its yield flags. The right
// evaluates at most once, as a unit, when a left slot the context needs
// yielded; its per-slot stores then fill only the slots whose left side
// yielded, so slot i yields exactly when every side's slot i does.
func (c *Compiler) extractGatingAndSlots(and *ast.InfixExpression, info *ExprInfo, needed []llvm.Value, temps []condTemp) ([]llvm.Value, []condTemp) {
	lConds := c.runTestedSide(and.Left, needed)

	// The solver rejects a left that cannot fail, so the fold is never nil.
	if c.foldSlotConds(lConds).IsNil() {
		panic("internal: value-position && requires a failable left operand")
	}

	slots := c.newLogicalSlots(info.OutTypes)
	taken := c.narrowNeeded(needed, lConds, len(slots))
	c.withCondBranch(c.orSlotConds(taken, "and_some_yielded"), "and_rhs", func() {
		c.markSlotChecks(and.Right, c.slotChecksWith(and, taken))
		c.resolveLogicalSide(slots, and.Right, taken)
	}, nil)

	return c.finishLogicalSlots(slots, and, temps)
}

// runTestedSide runs side, a condition whose value nothing takes, for its own
// need (ownNeed): its checks, and where they held its work, which a spine
// otherwise defers until a slot commits, so a divide in it still stops the
// program. It releases what side built and returns side's slot conditions.
func (c *Compiler) runTestedSide(side ast.Expression, needed []llvm.Value) []llvm.Value {
	if logical, ok := side.(*ast.InfixExpression); ok && (logical.IsLogicalOr() || logical.IsLogicalAnd()) {
		return c.testLogical(logical, needed)
	}

	before := c.frameMaskKeys()
	conds, temps := c.prepareSpine(side, needed, nil)

	if _, framed := c.requireCondLHSFrame()[key(c.FuncNameMangled, side)]; !framed {
		info := c.ExprCache[key(c.FuncNameMangled, side)]
		runs := c.narrowNeeded(c.ownNeed(info, needed), conds, len(info.OutTypes))
		reps := c.prepareRepeatedOperands(side, len(info.OutTypes), nil)
		repeated := repeatedByOperator(reps)
		for i, outType := range info.OutTypes {
			c.withCondBranch(slotCondAt(runs, i), fmt.Sprintf("tested_work_%d", i), func() {
				val, _ := c.spineSlotValue(side, i, outType, repeated)
				c.freeSymbolValue(val, "tested_value")
			}, nil)
		}
		c.releaseRepeatedOperands(reps)
	}

	c.freeCondTemps(temps)
	c.freeUnmovedMasksSince(before)
	return conds
}

// testLogical runs expr, an || or an && whose value nothing reads, for the
// slots needed names and returns its slot conditions, building no value. Each
// side runs as a tested side, the right one as a unit for the needed slots an
// ||'s left side missed or an &&'s held. A needed slot yields where the right
// side held it, or where an ||'s left side did.
func (c *Compiler) testLogical(expr *ast.InfixExpression, needed []llvm.Value) []llvm.Value {
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	needed = c.ownNeed(info, needed)
	n := len(info.OutTypes)

	lConds := c.runTestedSide(expr.Left, needed)
	held := c.narrowNeeded(needed, lConds, n)
	rightNeed := held
	if expr.IsLogicalOr() {
		rightNeed = c.narrowNeeded(needed, c.missedConds(lConds), n)
	}

	i1 := Int{Width: 1}
	rightHeld := c.clearedFlags("tested_rhs_held.mem", n)
	c.withCondBranch(c.orSlotConds(rightNeed, "tested_some_needed"), "tested_rhs", func() {
		c.markSlotChecks(expr.Right, c.slotChecksWith(expr, rightNeed))
		taken := c.narrowNeeded(rightNeed, c.runTestedSide(expr.Right, rightNeed), n)
		for i, flag := range rightHeld {
			c.createStore(c.trueIfNil(slotCondAt(taken, i)), flag, i1)
		}
	}, nil)

	conds := make([]llvm.Value, n)
	for i, flag := range rightHeld {
		conds[i] = c.createLoad(flag, i1, fmt.Sprintf("tested_rhs_held_%d", i))
		if expr.IsLogicalOr() {
			conds[i] = c.orSlotConds([]llvm.Value{slotCondAt(held, i), conds[i]}, fmt.Sprintf("tested_yield_%d", i))
		}
	}
	return conds
}

// finishLogicalSlots loads a ||/&& lowering's resolved slots, stashes them in
// the condLHS frame under the operator node, and tracks them as one
// unconditional temporary.
func (c *Compiler) finishLogicalSlots(slots []logicalSlot, node ast.Expression, temps []condTemp) ([]llvm.Value, []condTemp) {
	conds, loaded := c.loadLogicalResults(slots)
	frame := c.requireCondLHSFrame()
	frame[key(c.FuncNameMangled, node)] = loaded
	temps = append(temps, condTemp{expr: node, syms: loaded})
	return conds, temps
}

// orSlotConds ORs per-slot conditions into "any slot yields". A nil entry
// means that slot always yields, so the fold is nil (always).
func (c *Compiler) orSlotConds(conds []llvm.Value, name string) llvm.Value {
	var res llvm.Value
	for _, sc := range conds {
		if sc.IsNil() {
			return llvm.Value{}
		}
		if res.IsNil() {
			res = sc
			continue
		}
		res = c.builder.CreateOr(res, sc, name)
	}
	return res
}

// narrowNeeded is the needed slots of an n-slot node for which conds also
// holds: the slots an && or || right side must fill, or an operand after the
// checks before it.
func (c *Compiler) narrowNeeded(needed, conds []llvm.Value, n int) []llvm.Value {
	if needed == nil {
		return conds
	}
	narrowed := make([]llvm.Value, n)
	for i := range narrowed {
		narrowed[i] = c.andConds(slotCondAt(needed, i), slotCondAt(conds, i), fmt.Sprintf("need_%d", i))
	}
	return narrowed
}

// ownNeed is the need of a node with info's slots whose context needs the
// slots needed names. A node of one slot fills every slot it is repeated into,
// so it is needed where any of them is, as PIR's withNeed decides.
func (c *Compiler) ownNeed(info *ExprInfo, needed []llvm.Value) []llvm.Value {
	if len(info.OutTypes) > 1 || len(needed) <= 1 {
		return needed
	}
	some := c.orSlotConds(needed, "need_any")
	if some.IsNil() {
		return nil
	}
	return []llvm.Value{some}
}

// missedConds negates each slot's condition: the slots an || left side
// missed. A slot without a condition always yields, so it never misses.
func (c *Compiler) missedConds(conds []llvm.Value) []llvm.Value {
	missed := make([]llvm.Value, len(conds))
	for i, cond := range conds {
		if cond.IsNil() {
			missed[i] = llvm.ConstInt(c.mapToLLVMType(Int{Width: 1}), 0, false)
			continue
		}
		missed[i] = c.builder.CreateNot(cond, fmt.Sprintf("or_missed_%d", i))
	}
	return missed
}

// logicalSlot is one output slot of a value-position ||/&& lowering: the
// slot's type and the allocas holding its resolved value and yield flag.
type logicalSlot struct {
	outType Type
	value   llvm.Value // alloca for the resolved value
	yield   llvm.Value // i1 alloca: did this slot yield?
}

func (c *Compiler) newLogicalSlots(outTypes []Type) []logicalSlot {
	i1 := Int{Width: 1}
	i1Ty := c.mapToLLVMType(i1)
	slots := make([]logicalSlot, len(outTypes))
	for i, outType := range outTypes {
		slots[i] = logicalSlot{
			outType: outType,
			value:   c.createEntryBlockAlloca(c.mapToLLVMType(outType), fmt.Sprintf("logical_slot_%d.mem", i)),
			yield:   c.createEntryBlockAlloca(i1Ty, fmt.Sprintf("logical_yield_%d.mem", i)),
		}
		c.createStore(llvm.ConstInt(i1Ty, 0, false), slots[i].yield, i1)
	}
	return slots
}

// resolveLogicalSide resolves one ||/&& operand into the slots its context needs
// from it: a ||'s right side needs the slots its left side left empty, a &&'s
// right side the slots whose left side yielded.
func (c *Compiler) resolveLogicalSide(slots []logicalSlot, side ast.Expression, needed []llvm.Value) []llvm.Value {
	n := len(c.ExprCache[key(c.FuncNameMangled, side)].OutTypes)
	if n < len(slots) {
		return c.resolveRepeatedSide(slots, side, needed)
	}

	before := c.frameMaskKeys()
	conds, sideTemps := c.prepareSpine(side, needed, nil)
	takes := c.narrowNeeded(needed, conds, len(slots))
	reps := c.prepareRepeatedOperands(side, n, nil)
	repeated := repeatedByOperator(reps)

	for i, sl := range slots {
		c.withSlotCondBranch(side, i, slotCondAt(takes, i), fmt.Sprintf("logical_store_%d", i), func() {
			c.storeLogicalValue(side, i, sl, repeated)
		})
	}

	c.releaseRepeatedOperands(reps)
	c.freeCondTemps(sideTemps)
	c.freeUnmovedMasksSince(before)
	return conds
}

// resolveRepeatedSide resolves a single-slot side once, for its own need
// (ownNeed), into a slot of its own typed by the storage its value is copied
// from, and copies its value into every needed result slot, so each result
// slot owns its payload. The side's slot is released after the copies.
func (c *Compiler) resolveRepeatedSide(slots []logicalSlot, side ast.Expression, needed []llvm.Value) []llvm.Value {
	info := c.ExprCache[key(c.FuncNameMangled, side)]
	sideType := yieldedStorage(c.ExprCache, c.FuncNameMangled, c.FuncCache[c.FuncNameMangled].Vars, side, info.OutTypes)[0]
	if ptr, ok := sideType.(Ptr); ok {
		sideType = ptr.Elem
	}
	single := c.newLogicalSlots([]Type{sideType})
	conds := c.resolveLogicalSide(single, side, c.ownNeed(info, needed))
	yields, values := c.loadLogicalResults(single)

	for i, sl := range slots {
		take := c.andConds(slotCondAt(needed, i), yields[0], fmt.Sprintf("repeat_take_%d", i))
		c.withCondBranch(take, fmt.Sprintf("repeat_store_%d", i), func() {
			c.fillLogicalSlot(sl, c.deepCopyIfNeeded(values[0]), fmt.Sprintf("repeat_val_%d", i))
		}, nil)
	}

	c.freeSymbolValue(values[0], "repeated_side")
	return conds
}

// loadLogicalResults zero-seeds the slots that never yielded and returns the
// yield flags and loaded values per slot.
func (c *Compiler) loadLogicalResults(slots []logicalSlot) ([]llvm.Value, []*Symbol) {
	i1 := Int{Width: 1}
	conds := make([]llvm.Value, len(slots))
	loaded := make([]*Symbol, len(slots))
	for i, sl := range slots {
		yield := c.createLoad(sl.yield, i1, fmt.Sprintf("logical_yield_%d", i))
		c.withCondBranch(c.builder.CreateNot(yield, fmt.Sprintf("logical_zero_%d", i)), fmt.Sprintf("logical_seed_%d", i), func() {
			zero := c.makeZeroValue(sl.outType)
			c.createStore(zero.Val, sl.value, sl.outType)
		}, nil)
		conds[i] = yield
		loaded[i] = &Symbol{Val: c.createLoad(sl.value, sl.outType, fmt.Sprintf("logical_slot_%d", i)), Type: sl.outType}
	}
	return conds, loaded
}

// cleanupCondExprElse frees temporaries retained during cond-expr extraction
// that are not consumed when the condition evaluates to false, plus the frame
// masks a nested resolution has not already released.
func (c *Compiler) cleanupCondExprElse(temps []condTemp) {
	c.freeCondTemps(temps)
	c.freeUnmovedMasksSince(nil)
}

// compileCondExprValue gates value-position cond expressions on the ANDed
// per-slot conditions: comparisons compose as AND, and value-position ||/&&
// contribute their yield flags after resolving through logical slots.
func (c *Compiler) compileCondExprValue(expr ast.Expression, onTrue func()) {
	c.pushCondLHSFrame()
	defer c.popCondLHSFrame()

	conds, temps := c.extractSlotConds(expr, nil, nil)
	c.branchCond(c.foldSlotConds(conds), temps, onTrue, func() {})
}

// compileCondOperands leaves expr itself to the caller.
func (c *Compiler) compileCondOperands(expr ast.Expression, onTrue func()) {
	c.pushCondLHSFrame()
	defer c.popCondLHSFrame()

	cond, temps := c.extractChildConds(expr, nil)
	c.branchCond(cond, temps, onTrue, func() {})
}

func (c *Compiler) branchCond(cond llvm.Value, temps []condTemp, onTrue func(), onFalse func()) {
	before := c.branchBorrowedMarks(temps)
	var afterTrue borrowedMarks
	c.withCondBranch(cond, "cond", func() {
		onTrue()
		afterTrue = c.branchBorrowedMarks(temps)
	}, func() {
		// A value the true arm released is still live on this arm.
		before.restore()
		c.cleanupCondExprElse(temps)
		onFalse()
		afterTrue.add()
	})
}

// borrowedMarks records the compile-time Borrowed marks of the values a
// conditional branch's arms may release.
type borrowedMarks map[*Symbol]bool

// branchBorrowedMarks snapshots the marks of temps and of the current condLHS
// frame, which freeConsumedTemporary sets when it releases a value.
func (c *Compiler) branchBorrowedMarks(temps []condTemp) borrowedMarks {
	marks := borrowedMarks{}
	for _, tmp := range temps {
		for _, sym := range tmp.syms {
			marks[sym] = sym.Borrowed
		}
	}
	for _, syms := range c.currentCondLHSFrame() {
		for _, sym := range syms {
			marks[sym] = sym.Borrowed
		}
	}
	return marks
}

func (m borrowedMarks) restore() {
	for sym, borrowed := range m {
		sym.Borrowed = borrowed
	}
}

// add keeps every mark either arm set, so code after the branch sees a value
// released on both arms as released.
func (m borrowedMarks) add() {
	for sym, borrowed := range m {
		sym.Borrowed = sym.Borrowed || borrowed
	}
}

// consumed reports whether the true arm released sym: live before the branch,
// marked after it.
func consumed(sym *Symbol, before, afterTrue borrowedMarks) bool {
	return afterTrue[sym] && !before[sym]
}

// releaseConsumed frees, on a false arm whose code after the branch still
// cleans up, exactly what the true arm consumed. Values the true arm left
// alone stay for that later cleanup, on both arms. Retained operands and
// logical results are tracked in temps; comparison masks only in the frame.
func (c *Compiler) releaseConsumed(temps []condTemp, before, afterTrue borrowedMarks) {
	for _, tmp := range temps {
		var released []*Symbol
		for _, sym := range tmp.syms {
			if consumed(sym, before, afterTrue) {
				released = append(released, sym)
			}
		}
		c.freeTemporary(tmp.expr, released)
	}

	frame := c.requireCondLHSFrame()
	for _, exprKey := range releaseOrder(frame) {
		exprInfo := c.ExprCache[exprKey]
		if exprInfo == nil {
			continue
		}
		for i := range exprInfo.CompareModes {
			if exprInfo.IsMask(i) && consumed(frame[exprKey][i], before, afterTrue) {
				c.freeSymbolValue(frame[exprKey][i], "")
			}
		}
	}
}

// releaseOrder orders a condLHS frame's keys for release: last in source order
// first, as scopes release their bindings, so the emitted code is deterministic.
func releaseOrder(frame map[ExprKey][]*Symbol) []ExprKey {
	return slices.SortedFunc(maps.Keys(frame), laterSourceFirst)
}

// laterSourceFirst orders a before b when a comes later in the source.
func laterSourceFirst(a, b ExprKey) int {
	at, bt := a.Expr.Tok(), b.Expr.Tok()
	return cmp.Or(cmp.Compare(bt.Line, at.Line), cmp.Compare(bt.Column, at.Column))
}

// splitCondRanges collects merged ranges and boolean guard expressions from
// statement conditions. Once any condition contributes a range, every
// non-driver condition remains a per-iteration guard, including scalar
// conjuncts with no ranges of their own and selection drivers, whose read
// tests whether each point exists. Bare range drivers contribute only ranges.
// Returns nil, nil if no condition introduces ranges.
func (c *Compiler) splitCondRanges(conditions []ast.Expression) ([]*RangeInfo, []ast.Expression) {
	ranges := conditionRanges(c.ExprCache, c.FuncNameMangled, conditions)
	if len(ranges) == 0 {
		return nil, nil
	}

	var condExprs []ast.Expression
	for _, expr := range conditions {
		info := c.ExprCache[key(c.FuncNameMangled, expr)]
		if info.RangeDriverCond {
			continue
		}
		if info.Rewrite != nil {
			condExprs = append(condExprs, info.Rewrite)
			continue
		}
		condExprs = append(condExprs, expr)
	}
	return ranges, condExprs
}

// withCondRangeLoop sets up the shared loop+guard+branch scaffold used by
// both accumulation and iteration paths: loop over all ranges, evaluate
// conditions, branch on the combined result, and call body on the true path.
// Probes cover every expression that can issue array accesses inside that loop
// region, letting the affine fast path apply uniformly when it can be proven.
func (c *Compiler) withCondRangeLoop(allRanges []*RangeInfo, condExprs []ast.Expression, probes []ast.Expression, guardName, ifName, contName string, body func()) {
	c.withLoopNestVersioned(allRanges, probes, func() {
		if len(condExprs) == 0 {
			body()
			return
		}

		guardPtr := c.pushBoundsGuard(guardName)
		combinedCond := c.evalConditions(condExprs, guardPtr)
		c.popBoundsGuard()

		ifBlock, contBlock := c.createIfCont(combinedCond, ifName, contName)

		c.builder.SetInsertPointAtEnd(ifBlock)
		body()
		c.builder.CreateBr(contBlock)

		c.builder.SetInsertPointAtEnd(contBlock)
	})
}

type statementArrayCollector struct {
	literal     *ast.ArrayLiteral
	destination *ast.Identifier
	scalar      *ArrayAccumulator
	stacked     *stackedArrayAccumulator
}

func (c *Compiler) newStatementArrayCollector(lit *ast.ArrayLiteral, destination *ast.Identifier, arrayType Array) *statementArrayCollector {
	collector := &statementArrayCollector{
		literal:     lit,
		destination: destination,
	}
	if arrayLiteralHasArrayCells(lit, arrayType) {
		collector.stacked = c.newStackedArrayAccumulator(arrayType)
	} else {
		collector.scalar = c.NewArrayAccumulator(arrayType)
	}
	return collector
}

func (c *Compiler) appendStatementArrayCollector(collector *statementArrayCollector) {
	if collector.stacked != nil {
		c.appendStackedArrayCollector(collector.stacked, collector.literal)
		return
	}
	c.appendArrayLiteral(collector.scalar, collector.literal)
}

// finishStatementArrayCollectors commits the accumulated results only when the
// shared statement gate admitted an iteration; otherwise it keeps the seeded
// destinations and releases the unused accumulators.
func (c *Compiler) finishStatementArrayCollectors(collectors []*statementArrayCollector, didAdmit llvm.Value) {
	results := make([]*Symbol, len(collectors))
	for i, collector := range collectors {
		if collector.stacked != nil {
			results[i] = c.stackedArrayAccumulatorResult(collector.stacked)
		} else {
			results[i] = c.ArrayAccResult(collector.scalar)
		}
		c.ensureSeededDest(collector.destination, results[i])
	}

	c.withCondBranch(didAdmit, "collector_write", func() {
		for i, collector := range collectors {
			c.commitSlotValue(collector.destination, results[i])
		}
	}, func() {
		// Every accumulator owns a runtime vector even when it collected no
		// cells, so a blocked statement must release the uncommitted results.
		for _, result := range results {
			c.freeTemporarySymbol(result, "collector_skip")
		}
	})
}

// compileCondRangedStatement lowers ranged statement conditions.
// Statement conditions are shared across the whole assignment. They determine
// the outer admitted iteration domain, while each RHS expression keeps any
// extra local drivers to itself inside that shared gate. Top-level inline array
// literals accumulate across admitted iterations; all other outputs use normal
// conditional iteration (last value wins).
func (c *Compiler) compileCondRangedStatement(stmt *ast.LetStatement, condRanges []*RangeInfo, condExprs []ast.Expression) {
	assignExprs := []ast.Expression{}
	assignDests := []*ast.Identifier{}
	assignOutTypes := []Type{}
	assignCollectorTemps := []string{}
	// loopProbes collect every expression in the shared ranged-condition loop
	// that can issue array accesses, so affine versioning can prove the whole
	// region safe up front instead of only individual RHS shapes.
	loopProbes := append([]ast.Expression{}, condExprs...)

	collectors := []*statementArrayCollector{}

	targetIdx := 0
	for _, expr := range stmt.Value {
		info := c.ExprCache[key(c.FuncNameMangled, expr)]
		numOutputs := len(info.OutTypes)

		if lit, ok := expr.(*ast.ArrayLiteral); ok && isInlineArrayCollector(lit) {
			arrayType := info.OutTypes[0].(Array)
			collectors = append(collectors, c.newStatementArrayCollector(lit, stmt.Name[targetIdx], arrayType))

			resolvedLit, _ := c.resolveArrayLiteralRewrite(lit)
			loopProbes = append(loopProbes, resolvedLit)
			targetIdx += numOutputs
			continue
		}

		preparedExpr, collectorTemps := c.prepareCollectorTreeFor(expr, condRanges, condExprs)
		assignExprs = append(assignExprs, preparedExpr)
		loopProbes = append(loopProbes, preparedExpr)
		assignCollectorTemps = append(assignCollectorTemps, collectorTemps...)
		for i := 0; i < numOutputs; i++ {
			dest := stmt.Name[targetIdx+i]
			assignDests = append(assignDests, dest)
			assignOutTypes = append(assignOutTypes, c.bindingSlotType(dest.Value, info.OutTypes[i]))
		}
		targetIdx += numOutputs
	}

	hasAssigns := len(assignDests) > 0
	defer c.cleanupMaterializedCollectors(assignCollectorTemps)

	var assignSlots []OutputSlot
	if hasAssigns {
		assignSlots = c.createConditionalTempOutputsFor(assignDests, assignOutTypes)
	}

	appendCollectors := func() {
		for _, collector := range collectors {
			c.appendStatementArrayCollector(collector)
		}
	}

	var collectorAdmitted llvm.Value
	if len(collectors) > 0 {
		collectorAdmitted = c.createEntryBlockAlloca(c.Context.Int1Type(), "cond_collector_admitted")
		c.createStore(llvm.ConstInt(c.Context.Int1Type(), 0, false), collectorAdmitted, Int{Width: 1})
	}

	// Guards and RHS staging must read the same loop-carried destination slots.
	aliases := c.aliasCondDests(assignSlots)
	c.withCondRangeLoop(condRanges, condExprs, loopProbes, "cond_iter_guard", "cond_iter_if", "cond_iter_cont", func() {
		if !collectorAdmitted.IsNil() {
			c.createStore(llvm.ConstInt(c.Context.Int1Type(), 1, false), collectorAdmitted, Int{Width: 1})
		}
		c.compileCondRangedIteration(assignExprs, assignSlots, appendCollectors)
	})
	c.restoreCondDests(aliases)

	if hasAssigns {
		c.commitConditionalOutputs(assignSlots)
		DeleteBulk(c.Scopes, slotTempStrings(assignSlots))
	}

	if len(collectors) > 0 {
		didAdmit := c.createLoad(collectorAdmitted, Int{Width: 1}, "cond_collector_admitted")
		c.finishStatementArrayCollectors(collectors, didAdmit)
	}
}

// compileCondRangedIteration runs inside the per-iteration body of
// compileCondRangedStatement. It stages scalar assignments independently
// and appends array literal cells to accumulators.
func (c *Compiler) compileCondRangedIteration(
	assignExprs []ast.Expression,
	assignSlots []OutputSlot,
	appendCollectors func(),
) {
	// Accum-only: no assigns, just push cells.
	if len(assignSlots) == 0 {
		appendCollectors()
		return
	}

	// The outer statement condition admits one iteration here, but sibling RHS
	// expressions may still skip later in that same admitted step. Each RHS first
	// writes into a private stage temp under its own bounds guard, so a local skip
	// leaves that stage temp seeded with the prior value without suppressing
	// sibling RHS writes.
	stage := c.stageCondRangedAssignments(assignExprs, assignSlots)
	appendCollectors()
	c.commitCondRangedStages(assignSlots, stage)
}

// compileCondExprStatement handles let statements that have conditional
// expressions (comparisons) embedded in their value expressions. The
// statement condition gates every value; within the gate, each value
// branches on its own conditions, so p, q = a > 2, d < 10 evaluates each
// condition independently rather than ANDing them all-or-nothing.
func (c *Compiler) compileCondExprStatement(stmt *ast.LetStatement, stmtCond llvm.Value) {
	slots := c.createConditionalTempOutputs(stmt)

	targetIdx := 0
	for _, expr := range stmt.Value {
		info := c.ExprCache[key(c.FuncNameMangled, expr)]
		numOutputs := len(info.OutTypes)
		exprSlots := slots[targetIdx : targetIdx+numOutputs]

		// A ranged tree with a value-position ||/&& cannot lower inline: the
		// logical node needs extraction to pre-resolve it, and extraction needs
		// bound iterators. Loop first — the per-iteration
		// body re-enters the standard extraction with no pending ranges.
		if len(c.pendingLoopRanges(info.Ranges)) > 0 && treeHasLogicalCond(c.ExprCache, c.FuncNameMangled, expr) {
			c.withCondBranch(stmtCond, "ranged_logical", func() {
				c.stageCondRangedExpr(expr, exprSlots)
			}, nil)
			targetIdx += numOutputs
			continue
		}

		// A multi-return value expression whose slots carry independent
		// conditions (Pair > Pair, (Pair > Pair) + Pair(1, 1), Mix > Mix, ...)
		// commits each slot under its own condition: array slots mask
		// (overwrite), scalar slots keep the seeded prior value when their
		// condition fails — the same keep-old a single comparison gives. A
		// failing slot affects only itself. The cell-wise AND is reserved for
		// gate/condition position and || fallback; everything else keeps the
		// single ANDed gate below.
		if c.perSlotCommittable(expr, info) {
			c.compilePerSlotAssign(expr, info, exprSlots, stmtCond)
		} else {
			// The gate branches around the value, so a failed gate evaluates
			// none of it, not even the conditions inside it.
			c.withCondBranch(stmtCond, "stmt_cond", func() {
				c.compileCondExprValue(expr, func() {
					c.compileCondAssignments(exprSlots, []ast.Expression{expr})
				})
			}, nil)
		}

		targetIdx += numOutputs
	}

	c.commitConditionalOutputs(slots)
	DeleteBulk(c.Scopes, slotTempStrings(slots))
}

// perSlotCommittable reports whether expr commits slot-by-slot in value
// position: a multi-return expression whose root is a comparison, a
// value-position ||, or a slot-aligned arithmetic spine or negation over one,
// so each output slot carries its own condition. Excluded (they keep the single ANDed
// gate): single-return expressions, ranged expressions, and roots whose slots
// merge — a call's outputs are produced together, so every argument condition
// gates them all.
func (c *Compiler) perSlotCommittable(expr ast.Expression, info *ExprInfo) bool {
	if len(info.OutTypes) <= 1 {
		return false
	}
	if len(c.pendingLoopRanges(info.Ranges)) > 0 {
		return false
	}
	if !c.hasCondExprInTree(expr) {
		return false
	}
	return c.isSlotAlignedSpine(expr)
}

// isSlotAlignedSpine reports whether expr's root is a comparison, a
// value-position || or &&, or another operator over one — the shapes whose
// output slots stay aligned with their operands' slots, so per-slot
// conditions are well-defined all the way to the root.
func (c *Compiler) isSlotAlignedSpine(expr ast.Expression) bool {
	op, ok := expr.(ast.Operation)
	if !ok {
		return false
	}
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	if len(c.pendingLoopRanges(info.Ranges)) > 0 {
		return false
	}
	// Any conditional slot mode — comparison, mask, ||, && — makes this node
	// a per-slot root.
	if slices.ContainsFunc(info.CompareModes, func(m CondMode) bool { return m != CondNone }) {
		return true
	}
	return slices.ContainsFunc(op.Operands(), c.isSlotAlignedSpine)
}

// compilePerSlotAssign lowers a per-slot-committable value expression into its
// pre-seeded temp slots. Extraction evaluates the comparisons and spine leaves
// once (folding any out-of-bounds read into the affected lanes' conditions);
// each slot then commits under its own condition — array slots store their
// mask, scalar slots store their value when the slot condition holds and keep
// the seeded prior value otherwise. Spine arithmetic for a slot compiles
// inside that slot's branch, and an operator repeated into several slots in
// the first of them to run, so a combine (e.g. a division) runs only when a
// slot reading it commits, and in source order. The whole lowering sits behind
// any statement condition.
func (c *Compiler) compilePerSlotAssign(expr ast.Expression, info *ExprInfo, slots []OutputSlot, stmtCond llvm.Value) {
	c.withCondBranch(stmtCond, "stmt_cond", func() {
		c.pushCondLHSFrame()
		defer c.popCondLHSFrame()

		conds, temps := c.prepareSpine(expr, nil, nil)
		reps := c.prepareRepeatedOperands(expr, len(info.OutTypes), nil)
		repeated := repeatedByOperator(reps)

		outputs := make([]*Symbol, len(slots))
		for i, slot := range slots {
			outputs[i], _ = Get(c.Scopes, slot.temp.Value)
		}
		old := c.loadOutputValues(outputs, "old_slot")
		for i, outType := range info.OutTypes {
			c.storeSpineSlot(expr, i, slotCondAt(conds, i), outputs[i], outType, repeated)
		}
		c.freeReplacedOutputs(outputs, old)

		// Masks not moved into a slot (freed by a slot's else arm, or consumed
		// by arithmetic) are swept here; moved ones were marked at store.
		c.freeUnmovedMasksSince(nil)
		c.freeCondTemps(temps)
		c.releaseRepeatedOperands(reps)
	}, nil)
}

// prepareSpine extracts per-slot conditions for a spine and pre-evaluates its
// leaves. Comparisons are evaluated by extraction (retaining LHS values and
// masks in the condLHS frame); any other leaf (call, literal, identifier, ...)
// is evaluated once here, after the spine's checks and under a guard of them,
// and its slot values stashed in the frame, gated on its own condition when it
// has one — a call whose argument comparison fails must not run, and the slots
// reading it are gated by that same condition.
// needed is the slots expr's context still needs: nil means every slot, else
// slot i is needed while needed[i] holds (a nil entry always). Arithmetic,
// prefix operators and comparisons pass it to their operands, less the slots
// already failed, and an && or || runs its right side only for needed slots.
func (c *Compiler) prepareSpine(expr ast.Expression, needed []llvm.Value, temps []condTemp) ([]llvm.Value, []condTemp) {
	conds, leaves, temps := c.prepareSpineChecks(expr, needed, temps)
	if len(leaves) == 0 {
		return conds, temps
	}

	c.pushBoundsGuard("spine_leaves_guard")
	defer c.popBoundsGuard()

	n := len(c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes)
	for _, leaf := range leaves {
		c.guardSlots(expr, conds)
		var leafConds []llvm.Value
		leafConds, temps = c.prepareSpineLeaf(leaf, temps)
		conds = c.andOperandConds([][]llvm.Value{conds, leafConds}, n, "spine_and")
	}
	return conds, temps
}

// spineLeaf is a plain spine operand and what its own checks fold to.
type spineLeaf struct {
	expr ast.Expression
	cond llvm.Value
}

// prepareSpineChecks runs a spine's checks, each under a guard of those before
// it, the checks inside a plain leaf among them, and returns their conditions and
// the leaves left to run.
func (c *Compiler) prepareSpineChecks(expr ast.Expression, needed []llvm.Value, temps []condTemp) ([]llvm.Value, []spineLeaf, []condTemp) {
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	needed = c.ownNeed(info, needed)

	var conds []llvm.Value
	if or, ok := ast.IsLogicalOr(expr); ok && info.HasFallbackOr() {
		conds, temps = c.extractFallbackOrSlots(or, info, needed, temps)
		return conds, nil, temps
	}
	if and, ok := ast.IsLogicalAnd(expr); ok && info.HasCondAnd() {
		conds, temps = c.extractGatingAndSlots(and, info, needed, temps)
		return conds, nil, temps
	}

	infix, isInfix := expr.(*ast.InfixExpression)
	if isInfix && info.HasAnyComparison() && len(c.pendingLoopRanges(info.Ranges)) == 0 {
		conds, temps = c.extractComparisonSlots(infix, info, needed, temps)
		return conds, nil, temps
	}

	n := len(info.OutTypes)
	op, ok := expr.(ast.Operation)
	if !ok || !c.isSlotAlignedSpine(expr) {
		var leafConds []llvm.Value
		leafConds, temps = c.extractSlotConds(expr, nil, temps)
		leafCond := c.foldSlotConds(leafConds)
		return broadcastConds(leafCond, n), []spineLeaf{{expr, leafCond}}, temps
	}

	c.pushBoundsGuard("spine_checks_guard")
	defer c.popBoundsGuard()

	var leaves []spineLeaf
	for _, operand := range op.Operands() {
		var operandConds []llvm.Value
		var operandLeaves []spineLeaf
		operandConds, operandLeaves, temps = c.prepareSpineChecks(operand, c.narrowNeeded(needed, conds, n), temps)
		conds = c.andOperandConds([][]llvm.Value{conds, operandConds}, n, "spine_check")
		c.guardOperands(op, conds)
		leaves = append(leaves, operandLeaves...)
	}
	return conds, leaves, temps
}

// prepareSpineLeaf evaluates one non-comparison spine operand, stashes its slot
// values in the condLHS frame, and returns the conditions its reads add. A leaf
// with nested comparisons (e.g. a call with a conditional argument) is evaluated
// behind its own gate — the false arm stores typed nulls instead, which
// allocate nothing and which cleanup releases like any value, so cleanup stays
// unconditional. A slot that reads a gated leaf carries its condition, so it
// is skipped wherever its value would be a null.
func (c *Compiler) prepareSpineLeaf(leaf spineLeaf, temps []condTemp) ([]llvm.Value, []condTemp) {
	expr := leaf.expr
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	frame := c.requireCondLHSFrame()
	if leaf.cond.IsNil() {
		guardPtr := c.pushBoundsGuard("leaf_bounds_guard")
		syms := c.compileExpression(expr, nil)
		var boundsOK llvm.Value
		if c.stmtBoundsUsed() {
			boundsOK = c.createLoad(guardPtr, Int{Width: 1}, "leaf_bounds_ok")
		}
		c.popBoundsGuard()
		frame[key(c.FuncNameMangled, expr)] = syms
		temps = append(temps, condTemp{expr: expr, syms: syms})
		return broadcastConds(boundsOK, len(info.OutTypes)), temps
	}

	slots := make([]llvm.Value, len(info.OutTypes))
	for i, outType := range info.OutTypes {
		slots[i] = c.createEntryBlockAlloca(c.mapToLLVMType(outType), fmt.Sprintf("spine_leaf_%d.mem", i))
	}

	// The guard alloca lives in the entry block and is seeded in-bounds, so a
	// skipped leaf reads back as clean.
	guardPtr := c.pushBoundsGuard("leaf_bounds_guard")
	ifBlock, elseBlock, contBlock := c.createIfElseCont(leaf.cond, "spine_leaf_if", "spine_leaf_else", "spine_leaf_cont")

	before := c.branchBorrowedMarks(temps)
	c.builder.SetInsertPointAtEnd(ifBlock)
	syms := c.compileExpression(expr, nil)
	loaded := make([]*Symbol, len(info.OutTypes))
	for i, outType := range info.OutTypes {
		coerced := c.coerceSymbolForType(syms[i], outType, fmt.Sprintf("spine_leaf_val_%d", i))
		c.createStore(coerced.Val, slots[i], coerced.Type)
		loaded[i] = &Symbol{Type: outType, Borrowed: coerced.Borrowed}
	}
	afterTrue := c.branchBorrowedMarks(temps)
	c.builder.CreateBr(contBlock)

	// The leaf never ran on this arm, so what it consumed is still live here.
	c.builder.SetInsertPointAtEnd(elseBlock)
	before.restore()
	c.releaseConsumed(temps, before, afterTrue)
	for i, outType := range info.OutTypes {
		c.createStore(llvm.ConstNull(c.mapToLLVMType(outType)), slots[i], outType)
	}
	afterTrue.add()
	c.builder.CreateBr(contBlock)

	c.builder.SetInsertPointAtEnd(contBlock)
	var boundsOK llvm.Value
	if c.stmtBoundsUsed() {
		boundsOK = c.createLoad(guardPtr, Int{Width: 1}, "leaf_bounds_ok")
	}
	c.popBoundsGuard()

	for i, outType := range info.OutTypes {
		loaded[i].Val = c.createLoad(slots[i], outType, fmt.Sprintf("spine_leaf_%d", i))
	}
	frame[key(c.FuncNameMangled, expr)] = loaded
	temps = append(temps, condTemp{expr: expr, syms: loaded})
	return broadcastConds(boundsOK, len(info.OutTypes)), temps
}

// repeatedOperand caches the value of an operator of one slot that a node of
// several slots repeats. Which of those slots reads it first is known only at
// run time: that slot stores the value in mem and sets built, later slots
// reuse it, and the release frees it only where built is set.
type repeatedOperand struct {
	op      ast.Operation
	outType Type
	mem     llvm.Value
	built   llvm.Value
}

// prepareRepeatedOperands gives each operator of one slot that a node of
// expr's spine of n slots repeats an empty cache, which the first slot to read
// it fills, so the operator runs once, in source order, and only for a slot
// that runs. A node the frame holds, a check or a leaf, is computed once
// already.
func (c *Compiler) prepareRepeatedOperands(expr ast.Expression, n int, reps []repeatedOperand) []repeatedOperand {
	op, ok := expr.(ast.Operation)
	if _, framed := c.requireCondLHSFrame()[key(c.FuncNameMangled, expr)]; framed || !ok {
		return reps
	}
	if len(c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes) != n {
		return append(reps, c.newRepeatedOperand(op))
	}

	for _, operand := range op.Operands() {
		reps = c.prepareRepeatedOperands(operand, n, reps)
	}
	return reps
}

// newRepeatedOperand gives op an empty cache: built is cleared where the slots
// begin, each time they run.
func (c *Compiler) newRepeatedOperand(op ast.Operation) repeatedOperand {
	i1 := Int{Width: 1}
	outType := c.ExprCache[key(c.FuncNameMangled, op)].OutTypes[0]
	rep := repeatedOperand{
		op:      op,
		outType: outType,
		mem:     c.createEntryBlockAlloca(c.mapToLLVMType(outType), "repeated.mem"),
		built:   c.createEntryBlockAlloca(c.mapToLLVMType(i1), "repeated_built.mem"),
	}
	c.createStore(llvm.ConstInt(c.mapToLLVMType(i1), 0, false), rep.built, i1)
	return rep
}

// repeatedByOperator indexes reps by the operator each caches, for the slots
// that read them.
func repeatedByOperator(reps []repeatedOperand) map[ast.Expression]repeatedOperand {
	byOperator := make(map[ast.Expression]repeatedOperand, len(reps))
	for _, rep := range reps {
		byOperator[rep.op] = rep
	}
	return byOperator
}

// readRepeatedOperand returns rep's value for a slot to read, building it first
// where no slot before this one has. The operator's operands have one slot
// each, so none of them has a cache.
func (c *Compiler) readRepeatedOperand(rep repeatedOperand) *Symbol {
	i1 := Int{Width: 1}
	unbuilt := c.builder.CreateNot(c.createLoad(rep.built, i1, "repeated_built"), "repeated_unbuilt")
	c.withCondBranch(unbuilt, "repeated_build", func() {
		coerced := c.coerceSymbolForType(c.combineSpineOperator(rep.op, 0, rep.outType, nil), rep.outType, "repeated_val")
		c.createStore(coerced.Val, rep.mem, coerced.Type)
		c.createStore(llvm.ConstInt(c.mapToLLVMType(i1), 1, false), rep.built, i1)
	}, nil)
	return &Symbol{Val: c.createLoad(rep.mem, rep.outType, "repeated"), Type: rep.outType}
}

// releaseRepeatedOperands frees each cached operator that a slot built.
func (c *Compiler) releaseRepeatedOperands(reps []repeatedOperand) {
	i1 := Int{Width: 1}
	for _, rep := range reps {
		if !typeNeedsCleanup(rep.outType) {
			continue
		}
		c.withCondBranch(c.createLoad(rep.built, i1, "repeated_built"), "repeated_release", func() {
			c.freeSymbolValue(&Symbol{Val: c.createLoad(rep.mem, rep.outType, "repeated"), Type: rep.outType}, "repeated_free")
		}, nil)
	}
}

// storeSpineSlot stores output slot i of a per-slot spine into output, which
// keeps its seeded prior value when the slot condition fails. A borrowed value
// is copied first, since output must own what it holds.
func (c *Compiler) storeSpineSlot(expr ast.Expression, i int, cond llvm.Value, output *Symbol, outType Type, repeated map[ast.Expression]repeatedOperand) {
	c.withSlotCondBranch(expr, i, cond, "slot", func() {
		val, owned := c.spineSlotValue(expr, i, outType, repeated)
		toStore := val
		if !owned {
			toStore = c.deepCopyIfNeeded(val)
		}
		c.storeSymbolToSlot(output, toStore, output.Type.(Ptr).Elem, "slot_store")
		if owned {
			// Ownership moved into the slot; mark the source so mask cleanup
			// skips it (a fresh combine is simply discarded).
			val.Borrowed = true
		}
	})
}

// withSlotCondBranch emits store for slot i of expr under cond (unconditionally
// when nil). The skipped arm frees the mask that slot would have moved: masks
// are built during extraction, so a runtime-skipped store must release one.
func (c *Compiler) withSlotCondBranch(expr ast.Expression, i int, cond llvm.Value, name string, store func()) {
	c.withCondBranch(cond, name, store, func() {
		c.freeSkippedSlotMask(expr, i)
	})
}

// storeLogicalValue writes slot i of side into a ||/&& result slot and marks it
// yielded. A borrowed view must deref before the copy decision — a leaf's
// slot value may be Ptr-wrapped, and copying the wrapper aliases the pointee
// into a slot that outlives the freed source (a past double-free). A static
// string is left to the store's coercion, which copies only into heap-owned
// slot types.
func (c *Compiler) storeLogicalValue(side ast.Expression, i int, sl logicalSlot, repeated map[ast.Expression]repeatedOperand) {
	val, owned := c.spineSlotValue(side, i, sl.outType, repeated)
	if owned {
		val.Borrowed = true
	} else {
		val = c.derefIfPointer(val, fmt.Sprintf("logical_take_val_%d", i))
		val = c.deepCopyIfNeeded(val)
	}
	c.fillLogicalSlot(sl, val, fmt.Sprintf("logical_val_%d", i))
}

// fillLogicalSlot stores an owned value into a ||/&& result slot and marks it
// yielded.
func (c *Compiler) fillLogicalSlot(sl logicalSlot, val *Symbol, name string) {
	coerced := c.coerceSymbolForType(val, sl.outType, name)
	c.createStore(coerced.Val, sl.value, coerced.Type)
	i1 := Int{Width: 1}
	c.createStore(llvm.ConstInt(c.mapToLLVMType(i1), 1, false), sl.yield, i1)
}

// freeSkippedSlotMask frees the frame mask that slot i of expr would have
// moved, on the runtime path where the slot's store was skipped. The Borrowed
// mark set while building the store arm is ignored — these are exclusive
// runtime paths, and on this one the mask was never moved.
func (c *Compiler) freeSkippedSlotMask(expr ast.Expression, i int) {
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	if !info.IsMask(i) {
		return
	}
	syms, ok := c.requireCondLHSFrame()[key(c.FuncNameMangled, expr)]
	if !ok || syms[i] == nil {
		return
	}
	c.freeSymbolValue(syms[i], "skipped_mask")
}

// spineSlotValue returns slot i's value for a spine node: retained frame
// values for comparisons and pre-evaluated leaves, a repeated operator's
// cache from repeated, a freshly combined operator otherwise. owned reports
// whether the caller receives ownership (fresh combines and array masks) or a
// borrowed view it must copy on commit.
func (c *Compiler) spineSlotValue(expr ast.Expression, i int, outType Type, repeated map[ast.Expression]repeatedOperand) (*Symbol, bool) {
	frame := c.requireCondLHSFrame()
	if syms, ok := frame[key(c.FuncNameMangled, expr)]; ok {
		info := c.ExprCache[key(c.FuncNameMangled, expr)]
		if info.IsMask(i) {
			return syms[i], true
		}
		return slotAt(syms, i), false
	}
	if rep, ok := repeated[expr]; ok {
		return c.readRepeatedOperand(rep), false
	}

	op, ok := expr.(ast.Operation)
	if !ok {
		panic("internal: spine node missing pre-evaluated slot values")
	}
	return c.combineSpineOperator(op, i, outType, repeated), true
}

// combineSpineOperator combines slot i of op from its operands' slot i values.
func (c *Compiler) combineSpineOperator(op ast.Operation, i int, outType Type, repeated map[ast.Expression]repeatedOperand) *Symbol {
	// A node combined directly must be a plain operator: every conditional
	// node (comparison, mask, ||, &&) was pre-resolved into the frame, so a
	// conditional mode here means a new CondMode slipped past the spine
	// dispatch unclassified.
	if info := c.ExprCache[key(c.FuncNameMangled, op)]; info != nil &&
		slices.ContainsFunc(info.CompareModes, func(m CondMode) bool { return m != CondNone }) {
		panic(fmt.Sprintf("internal: conditional spine node %s combined as a plain operator", op.Op()))
	}

	operands := op.Operands()
	values := make([]*Symbol, len(operands))
	for j, operand := range operands {
		operandInfo := c.ExprCache[key(c.FuncNameMangled, operand)]
		values[j], _ = c.spineSlotValue(operand, i, slotAt(operandInfo.OutTypes, i), repeated)
	}
	val := c.compileOperation(op.Op(), values, outType)
	for j, operand := range operands {
		c.freeSpineIntermediate(operand, values[j], repeated)
	}
	return val
}

// freeSpineIntermediate frees an operand that spineSlotValue combined for one
// slot, once its parent has consumed it. Frame values (leaves, comparison LHS
// values, masks) are released by the spine's own cleanup, and a repeated
// operator by its cache's.
func (c *Compiler) freeSpineIntermediate(operand ast.Expression, sym *Symbol, repeated map[ast.Expression]repeatedOperand) {
	if _, framed := c.requireCondLHSFrame()[key(c.FuncNameMangled, operand)]; framed {
		return
	}
	if _, cached := repeated[operand]; cached {
		return
	}
	c.freeSymbolValue(sym, "spine_intermediate")
}

// frameMaskKeys snapshots the current condLHS frame's keys, so a nested
// resolution (a || operand) can clean up only the masks it stashed itself.
func (c *Compiler) frameMaskKeys() map[ExprKey]struct{} {
	keys := make(map[ExprKey]struct{})
	for exprKey := range c.requireCondLHSFrame() {
		keys[exprKey] = struct{}{}
	}
	return keys
}

// freeUnmovedMasksSince frees, last first in source order, array masks stashed
// in the condLHS frame since the snapshot (nil means all) that were not moved
// into a result slot, marking them borrowed so outer cleanups skip them.
func (c *Compiler) freeUnmovedMasksSince(before map[ExprKey]struct{}) {
	frame := c.requireCondLHSFrame()
	for _, exprKey := range releaseOrder(frame) {
		if _, ok := before[exprKey]; ok {
			continue
		}
		exprInfo := c.ExprCache[exprKey]
		if exprInfo == nil {
			continue
		}
		lhsSyms := frame[exprKey]
		for i := range exprInfo.CompareModes {
			if !exprInfo.IsMask(i) || lhsSyms[i].Borrowed {
				continue
			}
			c.freeSymbolValue(lhsSyms[i], "")
			lhsSyms[i].Borrowed = true
		}
	}
}

// freeCondTemps releases retained operand temporaries after per-slot commits.
// Committed values are copies (or transferred masks), so the sources are freed
// unconditionally; a skipped gated leaf holds nulls.
func (c *Compiler) freeCondTemps(temps []condTemp) {
	for _, tmp := range temps {
		c.freeTemporary(tmp.expr, tmp.syms)
	}
}

// withCondBranch emits onTrue under cond and onFalse (nillable) otherwise. A nil
// cond means unconditional: onTrue runs inline and onFalse is dead. Blocks are
// named name_if / name_else / name_cont.
func (c *Compiler) withCondBranch(cond llvm.Value, name string, onTrue, onFalse func()) {
	if cond.IsNil() {
		onTrue()
		return
	}

	if onFalse == nil {
		ifBlock, contBlock := c.createIfCont(cond, name+"_if", name+"_cont")
		c.builder.SetInsertPointAtEnd(ifBlock)
		onTrue()
		c.builder.CreateBr(contBlock)
		c.builder.SetInsertPointAtEnd(contBlock)
		return
	}

	ifBlock, elseBlock, contBlock := c.createIfElseCont(cond, name+"_if", name+"_else", name+"_cont")

	c.builder.SetInsertPointAtEnd(ifBlock)
	onTrue()
	c.builder.CreateBr(contBlock)

	c.builder.SetInsertPointAtEnd(elseBlock)
	onFalse()
	c.builder.CreateBr(contBlock)

	c.builder.SetInsertPointAtEnd(contBlock)
}

// commitSlotValue stores an owned value into the pre-seeded temp slot, freeing
// the slot's previous value unless it is a borrowed view. A static string is not
// copied here: under a StrG-typed slot it lives forever (a heap copy there would
// never be freed), and under an StrH-typed slot the store's coercion makes the
// owned copy.
func (c *Compiler) commitSlotValue(tempIdent *ast.Identifier, value *Symbol) {
	tempSym, _ := Get(c.Scopes, tempIdent.Value)
	slotElem := tempSym.Type.(Ptr).Elem
	oldValue := c.derefIfPointer(tempSym, tempIdent.Value+"_slot_old")

	c.storeSymbolToSlot(tempSym, value, slotElem, tempIdent.Value+"_slot_store")

	if c.skipBorrowedOldValueFree(oldValue) {
		return
	}
	c.freeSymbolValue(oldValue, tempIdent.Value+"_slot_old")
}
