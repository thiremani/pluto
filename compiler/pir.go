package compiler

import (
	"fmt"
	"slices"
	"strings"

	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/pir"
	"tinygo.org/x/go-llvm"
)

// lowerRoutedBody lowers a body's statements in order, routing each eligible
// assignment or print through a PIR plan recorded under the body's entry in
// c.Plans. The body is the script root (fn empty) or that of a function
// specialization without a range parameter, named by fn: a body a range
// parameter drives sits under a function-owned domain and keeps legacy
// lowering (matrix row 14b).
func (c *Compiler) lowerRoutedBody(stmts []ast.Statement, fn string) {
	// A statement may lower another body, so this body's entry comes first.
	body := len(c.Plans)
	c.Plans = append(c.Plans, nil)

	for _, stmt := range stmts {
		if !c.lowerPlanned(stmt, fn, body) {
			c.compileStatement(stmt)
		}
	}
}

// lowerPlanned plans and lowers stmt when the capability router (plan §16
// rule 2) accepts it; an accepted statement has no legacy fallback. An invalid
// plan is a compiler bug. It panics to recoverICE: skipping the statement
// would leave scope state inconsistent with the solved program for everything
// after it.
func (c *Compiler) lowerPlanned(stmt ast.Statement, fn string, body int) bool {
	switch s := stmt.(type) {
	case *ast.LetStatement:
		if !c.planGateEligible(s.Condition) || !c.planValuesEligible(s.Value, true) {
			return false
		}
		plan := c.buildLetPlan(s, fn)
		pir.Elaborate(plan)
		if err := pir.Validate(plan, planBindingCompatible); err != nil {
			panic(fmt.Sprintf("internal: invalid plan for %q: %v", s.String(), err))
		}
		c.Plans[body] = append(c.Plans[body], plan)
		c.promoteStatementBindings(s)
		c.lowerAssignPlan(plan)
		return true
	case *ast.PrintStatement:
		if !c.planValuesEligible(s.Expression.Arguments, false) {
			return false
		}
		plan := c.buildPrintPlan(s, fn)
		if err := pir.ValidatePrint(plan); err != nil {
			panic(fmt.Sprintf("internal: invalid plan for %q: %v", s.String(), err))
		}
		c.Plans[body] = append(c.Plans[body], plan)
		c.lowerPrintPlan(plan)
		return true
	}
	return false
}

// planGateEligible admits a statement without a gate, or one whose gate's
// conditions each plan as a node that is only tested (matrix row 15). One
// condition is the node the gate takes; several are the conjuncts of an &&,
// the sides of a last. A condition may have any number of slots, each of
// which the gate tests.
func (c *Compiler) planGateEligible(conds []ast.Expression) bool {
	for _, cond := range conds {
		if !c.planTestedEligible(cond) {
			return false
		}
	}
	return true
}

// planTestedEligible admits a condition that is only tested, a gate's or a
// side before the final one of a last: an || is a first, a comparison is a
// check, and any other is an eval, which the solver has left able to fail.
func (c *Compiler) planTestedEligible(cond ast.Expression) bool {
	if _, isOr := ast.IsLogicalOr(cond); isOr {
		return c.planFirstEligible(cond, false)
	}
	if c.scalarComparison(cond) {
		return c.planCheckEligible(cond)
	}
	return c.planExprEligible(cond, true)
}

// planCheckEligible admits a condition as one check: a comparison whose
// every slot is a scalar condition and whose operands plan, as
// planOperandEligible says. A chain's left operand is a condition, so a chain
// waits for the node that plans it. A left operand of one owned slot that
// several slots repeat would supply one value to each of them, a move no plan
// decides yet. A check with selections runs its own work only where they
// yielded, a scope no release of what the work builds records yet, so it
// holds no heap value.
func (c *Compiler) planCheckEligible(expr ast.Expression) bool {
	if !c.scalarComparison(expr) {
		return false
	}

	cmp := expr.(*ast.InfixExpression)
	types := c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes
	for _, operand := range cmp.Operands() {
		if !c.planOperandEligible(operand) {
			return false
		}
	}
	if len(pir.Selections(cmp)) > 0 {
		return c.unmanaged(cmp.Left, types)
	}
	return !c.repeatsOwned(cmp.Left, len(types))
}

// planOperandEligible admits an operand of a check: an expression an eval
// takes, an || or an && that is one of the check's selections, or an operator
// over such operands, which the check's own work applies to its selections'
// values. A check's selection is a first or a last as a side admits one whose
// value a mapping takes, supplying only unmanaged slots: the check reads its
// value and releases nothing of it.
func (c *Compiler) planOperandEligible(expr ast.Expression) bool {
	if _, isOr := ast.IsLogicalOr(expr); isOr {
		return c.planFirstEligible(expr, true) && c.suppliesUnmanaged(expr)
	}
	if _, isAnd := ast.IsLogicalAnd(expr); isAnd {
		return c.planLastEligible(expr, true) && c.suppliesUnmanaged(expr)
	}

	op, isOperation := expr.(ast.Operation)
	if !isOperation {
		return c.planExprEligible(expr, true)
	}
	if !c.planNodeEligible(expr) {
		return false
	}
	for _, operand := range op.Operands() {
		if !c.planOperandEligible(operand) {
			return false
		}
	}
	return true
}

// scalarComparison reports a comparison whose every slot is a scalar
// condition, a chain included; planCheckEligible decides whether it plans as
// a check. A lazy && or || is no comparison, and a comparison with a mask
// slot waits for the node that plans array comparisons.
func (c *Compiler) scalarComparison(expr ast.Expression) bool {
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	if len(info.CompareModes) == 0 {
		return false
	}
	for i := range info.CompareModes {
		if !info.IsCondScalar(i) {
			return false
		}
	}
	return true
}

// planValuesEligible reports whether every value of a statement is an
// expression the router admits, of a type plans carry. reads says whether a
// value may hold an index read: an assignment's commit resolves the skip, and
// a print has no plan node for it yet (matrix row 31). Only lowerRoutedBody's
// statements reach it, so none sits under a function-owned domain.
func (c *Compiler) planValuesEligible(exprs []ast.Expression, reads bool) bool {
	for _, expr := range exprs {
		info := c.ExprCache[key(c.FuncNameMangled, expr)]
		if !planValueTypesSupported(info.OutTypes) {
			return false
		}
		if !c.planValueEligible(expr, reads) {
			return false
		}
	}
	return true
}

// planValueEligible admits a value as one eval, as a check when it is a
// comparison, as a first when it is a value-position ||, or as a last when it
// is a value-position &&. A check, a first or a last plans where reads holds,
// in an assignment, and the solver has left a first a side that can fail
// before every fallback.
func (c *Compiler) planValueEligible(expr ast.Expression, reads bool) bool {
	if _, isAnd := ast.IsLogicalAnd(expr); isAnd {
		return reads && c.planLastEligible(expr, true)
	}
	if c.scalarComparison(expr) {
		return reads && c.planCheckEligible(expr)
	}
	if _, isOr := ast.IsLogicalOr(expr); !isOr {
		return c.planExprEligible(expr, reads)
	}
	return reads && c.planFirstEligible(expr, true)
}

// planFirstEligible admits an || as one first, each of whose sides plans and
// pairs with its slots; supplies says a mapping takes its value.
func (c *Compiler) planFirstEligible(expr ast.Expression, supplies bool) bool {
	n := len(c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes)
	for _, side := range fallbackSides(expr) {
		if !c.planSideEligible(side, n, supplies) {
			return false
		}
	}
	return true
}

// planSideEligible admits a side that pairs with the n slots of its first or
// last, taking its kind from the side itself as buildNode does: an && is a
// last, an || is a first, a comparison is a check, and any other expression
// is an eval. Where a mapping takes the value, as supplies says, a side of
// one slot that several repeat supplies no owned value, a move no plan
// decides yet.
func (c *Compiler) planSideEligible(side ast.Expression, n int, supplies bool) bool {
	if supplies && c.suppliesRepeatedOwned(side, n) {
		return false
	}

	if _, isAnd := ast.IsLogicalAnd(side); isAnd {
		return c.planLastEligible(side, supplies)
	}
	if _, isOr := ast.IsLogicalOr(side); isOr {
		return c.planFirstEligible(side, supplies)
	}
	if c.scalarComparison(side) {
		return c.planCheckEligible(side)
	}
	return c.planExprEligible(side, true)
}

// planLastEligible admits an && as one last: sides that are only tested, then
// a final side, whose value the last yields and which pairs with its slots;
// supplies says a mapping takes that value.
func (c *Compiler) planLastEligible(expr ast.Expression, supplies bool) bool {
	sides := lastSides(expr)
	for _, side := range sides[:len(sides)-1] {
		if !c.planTestedEligible(side) {
			return false
		}
	}
	n := len(c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes)
	return c.planSideEligible(sides[len(sides)-1], n, supplies)
}

// suppliesRepeatedOwned reports a side of one slot that n slots repeat, an
// owned value supplying it.
func (c *Compiler) suppliesRepeatedOwned(side ast.Expression, n int) bool {
	for _, value := range c.suppliedValues(side) {
		if c.repeatsOwned(value, n) {
			return true
		}
	}
	return false
}

// suppliesUnmanaged reports an expression whose every supplied value is
// unmanaged.
func (c *Compiler) suppliesUnmanaged(expr ast.Expression) bool {
	for _, value := range c.suppliedValues(expr) {
		if !c.unmanaged(value, c.ExprCache[key(c.FuncNameMangled, value)].OutTypes) {
			return false
		}
	}
	return true
}

// suppliedValues lists the expressions whose values expr supplies, in the
// order they run: an || each side's, an && its final side's, a comparison its
// left operand's, and any other expression its own. What an && only tests
// supplies nothing.
func (c *Compiler) suppliedValues(expr ast.Expression) []ast.Expression {
	if _, isAnd := ast.IsLogicalAnd(expr); isAnd {
		sides := lastSides(expr)
		return c.suppliedValues(sides[len(sides)-1])
	}
	if _, isOr := ast.IsLogicalOr(expr); isOr {
		var values []ast.Expression
		for _, side := range fallbackSides(expr) {
			values = append(values, c.suppliedValues(side)...)
		}
		return values
	}
	if c.scalarComparison(expr) {
		return []ast.Expression{expr.(*ast.InfixExpression).Left}
	}
	return []ast.Expression{expr}
}

// repeatsOwned reports a value of one owned slot that n slots repeat.
func (c *Compiler) repeatsOwned(expr ast.Expression, n int) bool {
	types := c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes
	return n > 1 && len(types) == 1 && c.planSlot(expr, types[0]).Ownership == pir.Owned
}

// unmanaged reports a value whose slots, of types, are each unmanaged.
func (c *Compiler) unmanaged(expr ast.Expression, types []Type) bool {
	for _, t := range types {
		if c.planSlot(expr, t).Ownership != pir.Unmanaged {
			return false
		}
	}
	return true
}

// lastSides lists the sides of an && in the order they run. A chain is
// conditions and then one value however it is grouped, so it is one list; any
// other expression is its own one side.
func lastSides(expr ast.Expression) []ast.Expression {
	and, isAnd := ast.IsLogicalAnd(expr)
	if !isAnd {
		return []ast.Expression{expr}
	}
	return append(lastSides(and.Left), lastSides(and.Right)...)
}

// fallbackSides lists the sides of an || in the order they are tried. A chain
// takes the first side that yields however it is grouped, so it is one list;
// any other expression is its own one side.
func fallbackSides(expr ast.Expression) []ast.Expression {
	or, isOr := ast.IsLogicalOr(expr)
	if !isOr {
		return []ast.Expression{expr}
	}
	return append(fallbackSides(or.Left), fallbackSides(or.Right)...)
}

func planValueTypesSupported(types []Type) bool {
	for _, t := range types {
		if !planValueTypeSupported(t) {
			return false
		}
	}
	return true
}

func planValueTypeSupported(t Type) bool {
	if !IsFullyResolvedType(t) {
		return false
	}
	switch t.Kind() {
	case IntKind, FloatKind, RangeKind, StrKind, ArrayKind, TableKind, StructKind:
		return true
	default:
		return false
	}
}

// planExprEligible accepts whitelisted node kinds with no range or
// conditional behavior at any depth. A field or
// column read plans only off an identifier the router can inspect and that
// is not widened; any other receiver fails closed. Deferred, not final: the
// widened case needs ownership resolved against the receiver's effective
// schema, as planSlot does for identifiers, once compileDotExpression types
// the column by that schema too. A call is admitted with arguments that
// cannot fail and none a range, so the callee writes every output.
//
// An index read plans where reads holds, where its failure skips the
// statement's own outcome: not below a literal cell, which zero-fills
// instead, or a call argument, whose failure keeps the call from running
// (matrix rows 2d, 6c).
func (c *Compiler) planExprEligible(expr ast.Expression, reads bool) bool {
	switch e := expr.(type) {
	case *ast.IntegerLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.Identifier,
		*ast.InfixExpression, *ast.PrefixExpression, *ast.RangeLiteral:
	case *ast.CallExpression, *ast.ArrayLiteral:
		reads = false
	case *ast.ArrayRangeExpression:
		if !reads {
			return false
		}
	case *ast.DotExpression:
		receiver, isIdent := e.Left.(*ast.Identifier)
		if !isIdent || c.widenedRead(receiver) {
			return false
		}
	default:
		return false
	}
	if !c.planNodeEligible(expr) {
		return false
	}
	for _, child := range ast.ExprChildren(expr) {
		if !c.planExprEligible(child, reads) {
			return false
		}
	}
	return true
}

// planNodeEligible reports an expression that has, at its own node, no range
// and no condition.
func (c *Compiler) planNodeEligible(expr ast.Expression) bool {
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	if info.HasRangeDrivers() || len(info.CollectRanges) > 0 {
		return false
	}
	for _, m := range info.CompareModes {
		if m != CondNone {
			return false
		}
	}
	return true
}

// planChecked reports an expression that holds an index read outside
// selections, the operand subtrees of a check's selections, which check their
// own: the reads whose bounds its node checks (plan §9).
func planChecked(expr ast.Expression, selections map[ast.Expression]bool) bool {
	if selections[expr] {
		return false
	}
	if _, isRead := expr.(*ast.ArrayRangeExpression); isRead {
		return true
	}
	for _, child := range ast.ExprChildren(expr) {
		if planChecked(child, selections) {
			return true
		}
	}
	return false
}

// planSkipPolicy is what a target holds where its mapping did not commit
// (plan §9): the value it had, or zero when the statement introduces it. A
// discard keeps nothing.
func planSkipPolicy(mayNotCommit bool, target pir.Target) pir.SkipPolicy {
	switch {
	case target.Kind == pir.DiscardTarget:
		return pir.NoSkipPolicy
	case mayNotCommit && target.Fresh:
		return pir.ZeroOnSkip
	case mayNotCommit:
		return pir.KeepOnSkip
	default:
		return pir.NoSkipPolicy
	}
}

// storedType is the type of the value a binding holds now, the source for
// ownership. It is the third type fact beside an RHS slot's semantic type
// (ExprCache.OutTypes) and a target's merged type (bindingSlotType), and it
// differs from both: a store keeps a heap string's flavor even into a binding
// declared static, and `text = "old"` stores a heap copy while a later read
// solves as StrG. A Ptr-wrapped binding stores its pointee.
func storedType(sym *Symbol) Type {
	if ptr, isPtr := sym.Type.(Ptr); isPtr {
		return ptr.Elem
	}
	return sym.Type
}

// widenedRead reports a binding read whose effective storage differs from
// its solved type.
func (c *Compiler) widenedRead(ident *ast.Identifier) bool {
	solved := c.ExprCache[key(c.FuncNameMangled, ident)].OutTypes[0]
	sym, _ := c.lookupNamedSymbol(ident.Value)
	return !TypeEqual(storedType(sym), solved)
}

// planSlot keeps the solver's type as the slot type and takes ownership from
// effective storage.
func (c *Compiler) planSlot(expr ast.Expression, t Type) pir.Slot {
	ident, isIdent := expr.(*ast.Identifier)
	storage := t
	if isIdent {
		sym, _ := c.lookupNamedSymbol(ident.Value)
		storage = storedType(sym)
	}
	if !typeNeedsCleanup(storage) {
		return pir.Slot{Type: t}
	}
	if isIdent {
		return pir.Slot{Type: t, Ownership: pir.Borrowed, Owner: ident.Value}
	}
	return pir.Slot{Type: t, Ownership: pir.Owned}
}

// planTarget describes one LHS slot. Only an existing binding has an old
// value to replace, so Fresh and HoldsHeap read c.Scopes, as the legacy
// old-value capture does. A function output is bound at function entry: it
// exists from the first statement on, holding its slot's seed until the body
// writes it.
func (c *Compiler) planTarget(ident *ast.Identifier) pir.Target {
	if isDiscard(ident) {
		return pir.Target{Kind: pir.DiscardTarget}
	}

	kind := pir.LocalTarget
	if _, isOutput := c.outputSlotTypes[ident.Value]; isOutput {
		kind = pir.OutputTarget
	}
	targetType := c.bindingSlotType(ident.Value, nil)
	sym, exists := Get(c.Scopes, ident.Value)
	return pir.Target{
		Kind: kind,
		Name: ident.Value,
		Type: targetType,

		TypeOwnsHeap: typeNeedsCleanup(targetType),
		Fresh:        !exists,
		HoldsHeap:    exists && typeNeedsCleanup(storedType(sym)),
	}
}

// buildLetPlan maps each expression's output slots onto the next targets in
// order; the solver validated that the totals match. A comparison becomes a
// check, an || a first and an && a last, each with the expression's slots. A
// statement's condition becomes the gate that takes it, whose region holds
// the values: a gate may leave every mapping unapplied.
func (c *Compiler) buildLetPlan(stmt *ast.LetStatement, fn string) *pir.AssignPlan {
	nameParts := make([]string, len(stmt.Name))
	for i, ident := range stmt.Name {
		nameParts[i] = ident.Value
	}
	plan := &pir.AssignPlan{
		Head:   pir.Head{Label: "assign " + strings.Join(nameParts, ", "), Func: fn, Source: stmt.Src},
		Commit: make([]pir.Mapping, 0, len(stmt.Name)),
	}

	cond, next := c.buildCondition(stmt.Condition)
	gated := cond != nil

	var values []pir.Node
	for _, expr := range stmt.Value {
		nodes := c.buildNode(expr, next, true)
		value := nodes[len(nodes)-1]
		id := next + sideOutcomes(nodes[:len(nodes)-1])
		mayNotCommit := gated || value.(pir.Outcome).MayFail()
		for slot := range pir.SlotCount(value) {
			c.mapNextTarget(plan, stmt, pir.OutcomeRef{Outcome: id, Slot: slot}, mayNotCommit)
		}
		values = append(values, nodes...)
		next += sideOutcomes(nodes)
	}

	plan.Execute = values
	if gated {
		condID := sideOutcomes(cond[:len(cond)-1])
		plan.Execute = append(cond, &pir.Gate{Cond: condID, Body: values})
	}
	return plan
}

// buildCondition plans a gate's conditions as the nodes of the region before
// the gate, the last of them the one it takes, and returns the outcome ID
// after them: one condition is a check, after its selections, a first or an
// eval, and the conjuncts of an && are the sides of a last whose slots are
// the final one's, each side before it folding into one bit. It returns no
// nodes for a statement without a gate.
func (c *Compiler) buildCondition(conds []ast.Expression) ([]pir.Node, pir.OutcomeID) {
	if len(conds) == 0 {
		return nil, 0
	}

	if len(conds) > 1 {
		last := c.buildLast(conds, c.planTypes(conds[len(conds)-1]), 0, 1, true)
		return []pir.Node{last}, pir.OutcomeID(pir.Outcomes(last))
	}
	nodes := c.buildNode(conds[0], 0, true)
	return nodes, sideOutcomes(nodes)
}

// buildNode plans expr as the nodes of a region that compute it, from id on,
// taking their kind from expr itself: an && is a last, an || a first, a
// comparison a check, after its selections, and any other expression an
// eval. The last node is expr's own. binds says a first or a last binds id,
// as a value, a gate's condition, or the node an align or an all names does;
// one that binds none, the value of a side, starts its own sides at id.
func (c *Compiler) buildNode(expr ast.Expression, id pir.OutcomeID, binds bool) []pir.Node {
	result, sideStart := pir.NoOutcome, id
	if binds {
		result, sideStart = id, id+1
	}

	if _, isAnd := ast.IsLogicalAnd(expr); isAnd {
		return []pir.Node{c.buildLast(lastSides(expr), c.planTypes(expr), result, sideStart, false)}
	}
	if _, isOr := ast.IsLogicalOr(expr); isOr {
		return []pir.Node{c.buildFirst(expr, result, sideStart)}
	}
	if c.scalarComparison(expr) {
		return c.buildCheck(expr.(*ast.InfixExpression), id)
	}
	return []pir.Node{c.buildEval(expr, id)}
}

// buildLast plans sides as one last of types whose outcome is result, its own
// sides starting at sideStart; result is pir.NoOutcome for a last that is a
// side of a first, which binds none. Its final side pairs with types; a side
// before it gates them, or folds into one bit in the last a gate takes, as
// gateList says this one is.
func (c *Compiler) buildLast(sides []ast.Expression, types []pir.Type, result, sideStart pir.OutcomeID, gateList bool) *pir.Last {
	last := &pir.Last{Result: result, Types: types, Sides: make([][]pir.Node, len(sides))}
	next := sideStart
	final := len(sides) - 1
	for i, side := range sides {
		var pairWith []pir.Type
		if i == final {
			pairWith = types
		}
		last.Sides[i] = c.buildSide(side, next, pairWith, gateList && i < final)
		next += sideOutcomes(last.Sides[i])
	}
	return last
}

// buildFirst plans the || expr as one first whose outcome is result, its own
// sides starting at sideStart, each pairing with its slots; result is
// pir.NoOutcome for a first that is a side of a last, which binds none.
func (c *Compiler) buildFirst(expr ast.Expression, result, sideStart pir.OutcomeID) *pir.First {
	sides := fallbackSides(expr)
	first := &pir.First{Result: result, Types: c.planTypes(expr), Sides: make([][]pir.Node, len(sides))}

	next := sideStart
	for i, side := range sides {
		first.Sides[i] = c.buildSide(side, next, first.Types, false)
		next += sideOutcomes(first.Sides[i])
	}
	return first
}

// buildSide plans one side of a first or a last as a region whose nodes
// start at id: the side's own nodes, the last of which binds no outcome where
// it is a first or a last, and nothing else, unless pairWith, the
// selection's types where the side pairs with them, has several for a side of
// one slot, which an align then repeats, or fold holds for a side of several
// slots, which an all then folds into one bit. The node an align or an all
// names binds an outcome.
func (c *Compiler) buildSide(side ast.Expression, id pir.OutcomeID, pairWith []pir.Type, fold bool) []pir.Node {
	count := len(c.ExprCache[key(c.FuncNameMangled, side)].OutTypes)
	repeat := count == 1 && len(pairWith) > 1
	if !repeat && !(fold && count > 1) {
		return c.buildNode(side, id, false)
	}

	nodes := c.buildNode(side, id, true)
	source := id + sideOutcomes(nodes[:len(nodes)-1])
	next := id + sideOutcomes(nodes)
	if repeat {
		return append(nodes, &pir.Align{Result: next, Types: pairWith, Source: source})
	}
	return append(nodes, &pir.All{Result: next, Source: source})
}

// sideOutcomes counts the outcomes a side's nodes bind.
func sideOutcomes(side []pir.Node) pir.OutcomeID {
	total := 0
	for _, node := range side {
		total += pir.Outcomes(node)
	}
	return pir.OutcomeID(total)
}

// buildCheck plans the comparison cmp as the nodes of a region from id on: a
// first or a last for each || and && its operands hold below their operators,
// each binding an outcome, then one check, whose outcome is its left operand,
// slot by slot, and whose selections they are.
func (c *Compiler) buildCheck(cmp *ast.InfixExpression, id pir.OutcomeID) []pir.Node {
	var nodes []pir.Node
	var refs []pir.SelectionRef
	selections := make(map[ast.Expression]bool)
	for _, sel := range pir.Selections(cmp) {
		selNodes := c.buildNode(sel, id, true)
		nodes = append(nodes, selNodes...)
		refs = append(refs, pir.SelectionRef{Expr: sel, Outcome: id})
		selections[sel] = true
		id += sideOutcomes(selNodes)
	}

	types := c.ExprCache[key(c.FuncNameMangled, cmp)].OutTypes
	check := &pir.Check{Result: id, Expr: cmp, Slots: make([]pir.Slot, len(types)), Selections: refs, Checked: planChecked(cmp, selections)}
	for slot, t := range types {
		check.Slots[slot] = c.planSlot(cmp.Left, t)
	}
	return append(nodes, check)
}

// buildEval plans expr as one eval.
func (c *Compiler) buildEval(expr ast.Expression, id pir.OutcomeID) *pir.Eval {
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	ev := &pir.Eval{Result: id, Expr: expr, Slots: make([]pir.Slot, len(info.OutTypes)), Checked: planChecked(expr, nil)}
	for slot, t := range info.OutTypes {
		ev.Slots[slot] = c.planSlot(expr, t)
	}
	return ev
}

// planTypes lists the solved type of each slot of expr, as a plan carries it.
func (c *Compiler) planTypes(expr ast.Expression) []pir.Type {
	solved := c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes
	types := make([]pir.Type, len(solved))
	for i, t := range solved {
		types[i] = t
	}
	return types
}

// mapNextTarget maps an outcome slot onto the statement's next target.
func (c *Compiler) mapNextTarget(plan *pir.AssignPlan, stmt *ast.LetStatement, outcome pir.OutcomeRef, mayNotCommit bool) {
	target := c.planTarget(stmt.Name[len(plan.Commit)])
	plan.Commit = append(plan.Commit, pir.Mapping{Target: target, Outcome: outcome, OnSkip: planSkipPolicy(mayNotCommit, target)})
}

// buildPrintPlan gives each argument to the invocation in source order: a
// string literal as itself, since print formats it in place, and any other
// argument as the outcome of its eval.
func (c *Compiler) buildPrintPlan(stmt *ast.PrintStatement, fn string) *pir.PrintPlan {
	plan := &pir.PrintPlan{Head: pir.Head{Label: "print", Func: fn, Source: stmt.Src}}
	for _, expr := range stmt.Expression.Arguments {
		if lit, isLit := expr.(*ast.StringLiteral); isLit {
			plan.Args = append(plan.Args, pir.PrintArg{Literal: lit})
			continue
		}

		ev := c.buildEval(expr, pir.OutcomeID(len(plan.Evals)))
		plan.Evals = append(plan.Evals, ev)
		plan.Args = append(plan.Args, pir.PrintArg{Outcome: ev.Result})
	}
	return plan
}

// planBindingCompatible is the validator's type relation: directional
// binding-slot compatibility, never display or mangle equality.
func planBindingCompatible(target, outcome pir.Type) bool {
	return bindingSlotCompatible(target.(Type), outcome.(Type))
}

// loweredSource is one eval or check that can supply a node's outcome, or the
// node an align repeats, taken whole, after it ran: its slots, in memory where
// it ran on a path of its own, and bits. ran: the node ran, nil where it ran
// wherever the sources before it failed. slotRan: each slot's work ran, nil
// where all ran with the node. yielded: each slot is the outcome, one bit
// covering all, nil where all yield where they ran. together: the node built
// all its slots, needed or not. transfer: which of a mapping's transfers its
// value takes, those of the plan's suppliers before it counted. An align's
// suppliers take one: none is owned or takes over its owner's value, and the
// validator holds a mapping's sources to storing or none storing.
type loweredSource struct {
	id       pir.OutcomeID
	out      []*Symbol
	ran      llvm.Value
	slotRan  []llvm.Value
	yielded  []llvm.Value
	together bool
	transfer int
}

// ranAt is the bit that says slot i of the selection src supplies ran: its
// own bit where its node's need was per slot, and otherwise the node's.
func (src loweredSource) ranAt(i int) llvm.Value {
	if src.slotRan != nil {
		return slotCondAt(src.slotRan, i)
	}
	return src.ran
}

// loweredNode is one node of a plan's execute region after it ran: the
// sources that can supply its outcome, in the order they were tried, and the
// groups of its slots that land together.
type loweredNode struct {
	id      pir.OutcomeID
	sources []loweredSource
	groups  [][]int
}

// landingGroups groups the slots of node that land together: every slot of an
// eval, whose slots yield as one, and each slot on its own of any other node,
// whose slots yield apart.
func landingGroups(node pir.Node) [][]int {
	n := pir.SlotCount(node)
	if _, isEval := node.(*pir.Eval); isEval {
		all := make([]int, n)
		for i := range all {
			all[i] = i
		}
		return [][]int{all}
	}

	groups := make([][]int, n)
	for i := range groups {
		groups[i] = []int{i}
	}
	return groups
}

// lowerAssignPlan implements an elaborated plan (plan §6, §9, §13) and
// decides nothing itself: old values are captured before any eval runs, each
// outcome's mappings land where it yielded, and the releases of replaced
// values run after every mapping has landed, so a swap never reads a freed
// payload. Under a gate the values run and commit only where every slot of its
// condition yielded, so every binding has storage both paths reach before
// they part. A target the statement introduces is no name until the values
// have run: a string's marker that spells it stays text.
func (c *Compiler) lowerAssignPlan(plan *pir.AssignPlan) {
	c.pushStmtCtx()
	defer c.popStmtCtx()
	c.currentStmtCtx().plan = plan

	// What each commit replaces, by target.
	replaced := make(map[string]*Symbol)
	for _, name := range plan.Replaced {
		sym, _ := Get(c.Scopes, name)
		replaced[name] = c.derefIfPointer(sym, name+"_old_load")
	}

	cond := plan.Condition()
	if cond == nil {
		nodes := c.lowerValues(plan)
		c.nameFreshTargets(c.backBranchedTargets(plan), replaced)
		c.commitValues(plan, nodes, replaced)
		return
	}

	admitted := c.foldSlotConds(c.lowerTested(cond, nil, plan.Tested))
	fresh := c.backBranchedTargets(plan)
	c.withCondBranch(admitted, "gate", func() {
		nodes := c.lowerValues(plan)
		c.nameFreshTargets(fresh, replaced)
		c.commitValues(plan, nodes, replaced)
	}, nil)
}

// lowerTested runs a node only tested, a gate's condition or a side before a
// last's final one, under need (one bit per slot, nil for all; a node of one
// slot is needed whenever it runs), and returns the bits that say which slots
// yielded, none nil, as validation holds such a node to failing. Each eval or
// check releases what it built where it built it. A first or a last runs its
// sides on paths of their own, so its bits sit in memory, cleared before.
func (c *Compiler) lowerTested(node pir.Node, need []llvm.Value, tested []pir.OutcomeRef) []llvm.Value {
	need = nodeNeed(node, need)

	switch n := node.(type) {
	case *pir.First:
		yielded := c.clearedFlags("first_tested.mem", len(n.Types))
		c.lowerTestedFirst(n.Sides, need, tested, yielded)
		return c.loadFlags(yielded, "first_tested")
	case *pir.Last:
		yielded := c.clearedFlags("last_yielded.mem", len(n.Types))
		c.lowerTestedLast(n.Sides, need, tested, yielded)
		return c.loadFlags(yielded, "last_yielded")
	}

	src := c.lowerSource(node.(pir.Supplier), need)
	c.dropBuiltSlots(tested, src, "check_free")
	return src.yielded
}

// lowerTestedSide runs a side that is only tested and returns its bits, as
// lowerTested returns a node's: the node an align repeats has one slot and
// runs whole, and an all folds the slots of the node it names, each of which
// is needed, into one bit.
func (c *Compiler) lowerTestedSide(side []pir.Node, need []llvm.Value, tested []pir.OutcomeRef) []llvm.Value {
	switch side[len(side)-1].(type) {
	case *pir.Align:
		return c.lowerTested(side[len(side)-2], nil, tested)
	case *pir.All:
		return []llvm.Value{c.foldSlotConds(c.lowerTested(side[len(side)-2], nil, tested))}
	}
	return c.lowerTested(side[len(side)-1], need, tested)
}

// lowerTestedFirst runs the first of sides under need into yielded and, for
// the needed slots it left empty, the sides after it.
func (c *Compiler) lowerTestedFirst(sides [][]pir.Node, need []llvm.Value, tested []pir.OutcomeRef, yielded []llvm.Value) {
	held := c.lowerTestedSide(sides[0], need, tested)
	c.storeYields(yielded, need, held)
	if len(sides) == 1 {
		return
	}

	missing := c.narrowNeeded(need, c.notBits(held, "first_failed"), len(need))
	c.withNeed(missing, "first_fallback", func(inner []llvm.Value) {
		c.lowerTestedFirst(sides[1:], inner, tested, yielded)
	})
}

// lowerTestedLast runs the first of sides under need and, for the needed
// slots it yielded, the sides after it; the final side sets yielded.
func (c *Compiler) lowerTestedLast(sides [][]pir.Node, need []llvm.Value, tested []pir.OutcomeRef, yielded []llvm.Value) {
	held := c.lowerTestedSide(sides[0], need, tested)
	if len(sides) == 1 {
		c.storeYields(yielded, need, held)
		return
	}

	c.withNeed(c.narrowNeeded(need, held, len(need)), "last_next", func(inner []llvm.Value) {
		c.lowerTestedLast(sides[1:], inner, tested, yielded)
	})
}

// nodeNeed is the need node runs under where its context's is need: a node of
// one slot is needed whenever it runs.
func nodeNeed(node pir.Node, need []llvm.Value) []llvm.Value {
	if pir.SlotCount(node) == 1 {
		return nil
	}
	return need
}

// withNeed runs body where some slot need names is needed, handing it the
// need body runs under: a need of one bit is the branch itself, so every slot
// is needed inside it, and nil needs every slot everywhere.
func (c *Compiler) withNeed(need []llvm.Value, name string, body func([]llvm.Value)) {
	if len(need) == 1 {
		c.withCondBranch(need[0], name, func() { body(nil) }, nil)
		return
	}
	c.withCondBranch(c.orSlotConds(need, "need_any"), name, func() { body(need) }, nil)
}

// storeYields records in flags the slots a side yielded: those need names
// where held says they yielded. Where need is nil every slot was empty before
// the side ran, so the bits are stored as they are; otherwise they join what
// the sides before set.
func (c *Compiler) storeYields(flags, need, held []llvm.Value) {
	i1 := Int{Width: 1}
	for i, flag := range flags {
		bit := slotCondAt(held, i)
		if need != nil {
			before := c.createLoad(flag, i1, "yielded_before")
			bit = c.builder.CreateOr(before, c.andConds(slotCondAt(need, i), bit, "yielded_needed"), "yielded_now")
		}
		c.createStore(bit, flag, i1)
	}
}

// notBits negates each bit.
func (c *Compiler) notBits(bits []llvm.Value, name string) []llvm.Value {
	negated := make([]llvm.Value, len(bits))
	for i, bit := range bits {
		negated[i] = c.builder.CreateNot(bit, name)
	}
	return negated
}

// lowerValues runs the nodes whose outcomes the commit maps.
func (c *Compiler) lowerValues(plan *pir.AssignPlan) []loweredNode {
	var nodes []loweredNode
	for _, node := range plan.Values() {
		switch n := node.(type) {
		case pir.Supplier:
			src := c.lowerSource(n, nil)
			nodes = append(nodes, loweredNode{id: src.id, sources: []loweredSource{src}, groups: landingGroups(n)})
		case *pir.First:
			nodes = append(nodes, c.lowerSelection(n.Result, n, firstFlags, plan.Tested))
		case *pir.Last:
			nodes = append(nodes, c.lowerSelection(n.Result, n, lastFlags, plan.Tested))
		}
	}
	return nodes
}

// lowerSource runs an eval or a check where need, nil for every slot, names
// the slots its context needs: its outcome, and the bits that say which
// slots ran and yielded.
func (c *Compiler) lowerSource(sup pir.Supplier, need []llvm.Value) loweredSource {
	src := loweredSource{slotRan: need, together: pir.BuildsTogether(sup)}
	if check, isCheck := sup.(*pir.Check); isCheck {
		src.id = check.Result
		src.out, src.yielded = c.lowerCheck(check, need)
		return src
	}

	ev := sup.(*pir.Eval)
	out, yielded := c.lowerEval(ev, need)
	src.id, src.out = ev.Result, out
	if !yielded.IsNil() {
		src.yielded = []llvm.Value{yielded}
	}
	return src
}

// commitValues lands every node's mappings, then runs the releases that
// follow them.
func (c *Compiler) commitValues(plan *pir.AssignPlan, nodes []loweredNode, replaced map[string]*Symbol) {
	for _, n := range nodes {
		for _, group := range n.groups {
			c.landGroup(plan, n, group)
		}
	}

	for _, n := range nodes {
		c.dropUnneeded(plan, n)
	}
	for _, n := range nodes {
		c.dropDiscarded(plan, n, 0)
	}
	for _, n := range nodes {
		for _, group := range n.groups {
			c.withCondBranch(c.groupYielded(n, group), "assign_free", func() {
				c.dropReplaced(plan, n.id, group, replaced)
			}, nil)
		}
	}
}

// lowerCheck compares a check's operands, under need as lowerSource takes it,
// once its selections ran. It returns the left operand, which is the
// check's outcome, and the bits that say which slots yielded. A read past the
// end in its own operands gives a zero the comparison still computes with,
// and clears every bit.
func (c *Compiler) lowerCheck(ch *pir.Check, need []llvm.Value) ([]*Symbol, []llvm.Value) {
	selectionValues, need := c.lowerCheckSelections(ch, need)
	if !ch.Checked {
		return c.compareSlots(ch, need, selectionValues)
	}

	guard := c.pushBoundsGuard("check_bounds_guard")
	defer c.popBoundsGuard()

	out, held := c.compareSlots(ch, need, selectionValues)
	inBounds := c.createLoad(guard, Int{Width: 1}, "check_bounds_ok")
	for i := range held {
		held[i] = c.builder.CreateAnd(held[i], inBounds, "check_yielded")
	}
	return out, held
}

// lowerCheckSelections runs a check's selections, in source order, each for
// the slots its context needs that those before it yielded, and returns their
// values by the operand subtree each computes, nil for a check with no
// selections, and the need the check's own work runs under: the slots every
// one of them yielded.
func (c *Compiler) lowerCheckSelections(ch *pir.Check, need []llvm.Value) (map[ast.Expression][]*Symbol, []llvm.Value) {
	if len(ch.Selections) == 0 {
		return nil, need
	}

	plan := c.currentStmtCtx().plan
	selectionValues := make(map[ast.Expression][]*Symbol, len(ch.Selections))
	for _, sel := range ch.Selections {
		values, yielded := c.lowerWhole(plan.Find(sel.Outcome), need, plan.Tested)
		selectionValues[sel.Expr] = values
		need = c.narrowNeeded(need, yielded, len(ch.Slots))
	}
	return selectionValues, need
}

// wholeFlags names the flags of the sources of a node taken whole.
var wholeFlags = flagNames{ran: "whole_ran", yielded: "whole_yielded"}

// lowerWhole runs a node taken as one value, a check's selection or a node an
// align repeats, where some slot need names is needed, and returns its value,
// each slot taking the first source that yielded it, and the bits that say
// which slots yielded, nil where every needed one did. Its flags are cleared
// before it runs, so they read false where it did not.
func (c *Compiler) lowerWhole(node pir.Node, need []llvm.Value, tested []pir.OutcomeRef) ([]*Symbol, []llvm.Value) {
	n := pir.SlotCount(node)
	flags := c.appendSideFlags(nil, node, false, n, wholeFlags)
	sources := make([]loweredSource, len(flags))
	c.withNeed(need, "whole", func(inner []llvm.Value) {
		c.lowerSupplying(node, nodeNeed(node, inner), tested, "", sources, flags)
	})
	c.loadSources(sources, flags, n, wholeFlags)
	values := c.selectedValues(sources, n)
	if !node.(pir.Outcome).MayFail() {
		return values, nil
	}
	return values, c.wholeYields(sources, n)
}

// selectedValues gives each of n slots the value of the first of sources
// that yielded it, and the last one's where none before it did.
func (c *Compiler) selectedValues(sources []loweredSource, n int) []*Symbol {
	values := make([]*Symbol, n)
	for i := range values {
		last := c.derefIfPointer(slotAt(sources[len(sources)-1].out, i), "whole_value")
		value := last.Val
		for s := len(sources) - 2; s >= 0; s-- {
			other := c.derefIfPointer(slotAt(sources[s].out, i), "whole_value").Val
			value = c.builder.CreateSelect(slotCondAt(sources[s].yielded, i), other, value, "whole_select")
		}
		values[i] = &Symbol{Val: value, Type: last.Type}
	}
	return values
}

// wholeYields is the bits that say which of n slots some of sources yielded,
// as groupYielded gives a group's, for a node taken whole that can fail.
func (c *Compiler) wholeYields(sources []loweredSource, n int) []llvm.Value {
	yielded := make([]llvm.Value, n)
	for i := range yielded {
		yielded[i] = c.groupYielded(loweredNode{sources: sources}, []int{i})
	}
	return yielded
}

// compareSlots compares a check's operands slot by slot: whole where every
// slot is needed and it has no selections, and otherwise only the needed
// slots, reading each selection's value where its operand spells it.
func (c *Compiler) compareSlots(ch *pir.Check, need []llvm.Value, selectionValues map[ast.Expression][]*Symbol) ([]*Symbol, []llvm.Value) {
	if selectionValues != nil {
		return c.compareWithSelections(ch, need, selectionValues)
	}
	if need == nil {
		return c.compareOperands(ch.Expr, len(ch.Slots))
	}
	return c.slotwiseCheck(ch, need)
}

// compareWithSelections compares the operands of a check with selections
// where some slot need names is needed, reading each selection's value where
// its operand spells it: the operands' leaves run there, and each needed
// slot's comparison on that slot's own path. Whether each slot held, and the
// left operand, sit in memory, which reads false and no value where it did
// not run.
func (c *Compiler) compareWithSelections(ch *pir.Check, need []llvm.Value, selectionValues map[ast.Expression][]*Symbol) ([]*Symbol, []llvm.Value) {
	held := c.clearedFlags("check_held.mem", len(ch.Slots))
	var staged []*Symbol
	c.withNeed(need, "check_selections", func(inner []llvm.Value) {
		staged = c.stageSelectionCompare(ch, inner, selectionValues, held)
	})
	return c.derefSlots(staged), c.loadFlags(held, "check_held")
}

// stageSelectionCompare compares a check's operands under need, as
// slotwiseCheck does, storing in held whether each slot held, and stages each
// slot of the left operand in memory.
func (c *Compiler) stageSelectionCompare(ch *pir.Check, need []llvm.Value, selectionValues map[ast.Expression][]*Symbol, held []llvm.Value) []*Symbol {
	left, right, rightIsLeaf := c.slotwiseOperands(ch.Expr, need, selectionValues)
	c.compareEach(ch.Expr, need, left, right, rightIsLeaf, held)

	out := make([]*Symbol, len(ch.Slots))
	for i := range out {
		out[i] = slotAt(left, i)
	}
	return c.stageSlots(out, "check_left.mem")
}

// compareOperands evaluates a comparison of n slots: its left operand and the
// bits that say whether the comparison holds for each slot. The right operand
// is only compared, so it is released here.
func (c *Compiler) compareOperands(cmp *ast.InfixExpression, n int) ([]*Symbol, []llvm.Value) {
	left := c.compileExpression(cmp.Left, nil)
	right := c.compileExpression(cmp.Right, nil)
	out := make([]*Symbol, n)
	held := make([]llvm.Value, n)
	for i := range n {
		out[i], held[i] = c.compareScalars(cmp.Operator, slotAt(left, i), slotAt(right, i))
	}
	c.freeTemporary(cmp.Right, right)
	return out, held
}

// lowerEval compiles one eval under need and returns its outcome with the bit
// that says whether it yielded, nil for an eval that always does. A checked
// eval runs under a bounds guard of its own, which each of its index reads
// ANDs its in-bounds bit into (plan §9). A read past the end gives a zero
// later operators still compute with, and a call after it does not run.
func (c *Compiler) lowerEval(ev *pir.Eval, need []llvm.Value) ([]*Symbol, llvm.Value) {
	if !ev.Checked {
		return c.evalSlots(ev, need), llvm.Value{}
	}

	guard := c.pushBoundsGuard("assign_bounds_guard")
	defer c.popBoundsGuard()

	out := c.evalSlots(ev, need)
	return out, c.createLoad(guard, Int{Width: 1}, "assign_bounds_ok")
}

// evalSlots compiles an eval whole where every slot is needed, and otherwise
// only its needed slots.
func (c *Compiler) evalSlots(ev *pir.Eval, need []llvm.Value) []*Symbol {
	if need == nil {
		return c.compileExpression(ev.Expr, nil)
	}
	return c.slotwiseEval(ev, need)
}

// slotwiseEval compiles an eval of several slots where only those need names
// are needed (plan §4), the counterpart of legacy's per-slot spine. An eval
// whose slots come from a call is that call's outcome.
func (c *Compiler) slotwiseEval(ev *pir.Eval, need []llvm.Value) []*Symbol {
	out, _ := c.slotwiseValue(ev.Expr, need, nil)
	return out
}

// slotwiseValue compiles expr under need in evaluation order and returns its
// value per slot, and whether expr is a leaf: a node of no operator or of one
// slot, which runs whole wherever some slot is needed, every slot it feeds
// reading its one value, or one of a check's selections, whose value its node
// gives. What a leaf operand built is released once, after the work that
// reads it. An operator over several slots compiles its operands first, then
// each needed slot's work on that slot's own path, staged in memory, so a
// needed slot's zero divisor stops before a later read clears the guard.
func (c *Compiler) slotwiseValue(expr ast.Expression, need []llvm.Value, selectionValues map[ast.Expression][]*Symbol) ([]*Symbol, bool) {
	if values, isSelection := selectionValues[expr]; isSelection {
		return values, true
	}
	op, isOperation := expr.(ast.Operation)
	types := c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes
	if !isOperation {
		return c.compileExpression(expr, nil), true
	}
	if len(types) == 1 {
		return c.wholeValue(op, types[0], selectionValues), true
	}

	operands := op.Operands()
	values := make([][]*Symbol, len(operands))
	leaves := make([]bool, len(operands))
	for j, operand := range operands {
		values[j], leaves[j] = c.slotwiseValue(operand, need, selectionValues)
	}

	mems := make([]llvm.Value, len(types))
	for i, t := range types {
		mems[i] = c.createEntryBlockAlloca(c.mapToLLVMType(t), "slot_value.mem")
		c.withCondBranch(slotCondAt(need, i), "slot_need", func() {
			c.stageSlotValue(op, i, values, leaves, mems[i], t)
		}, nil)
	}
	for j, operand := range operands {
		if leaves[j] {
			c.freeTemporary(operand, values[j])
		}
	}

	out := make([]*Symbol, len(types))
	for i, t := range types {
		out[i] = &Symbol{Val: c.createLoad(mems[i], t, "slot_value"), Type: t}
	}
	return out, false
}

// stageSlotValue applies op to slot i of its operands' values and stores the
// result, of type t, in mem. An operand's slot that its own operator built is
// released once op has consumed it.
func (c *Compiler) stageSlotValue(op ast.Operation, i int, values [][]*Symbol, leaves []bool, mem llvm.Value, t Type) {
	args := make([]*Symbol, len(values))
	for j := range values {
		args[j] = slotAt(values[j], i)
	}
	coerced := c.coerceSymbolForType(c.compileOperation(op.Op(), args, t), t, "slot_value_coerced")
	c.createStore(coerced.Val, mem, coerced.Type)
	for j := range values {
		if !leaves[j] {
			c.freeSymbolValue(args[j], "slot_intermediate")
		}
	}
}

// wholeValue compiles an operator of one slot, of type t, whole: through the
// expression compiler, or, where it holds a check's selection, from its
// operands' values, each a leaf, which it releases once it has consumed them.
func (c *Compiler) wholeValue(op ast.Operation, t Type, selectionValues map[ast.Expression][]*Symbol) []*Symbol {
	if !holdsSelection(op, selectionValues) {
		return c.compileExpression(op, nil)
	}

	operands := op.Operands()
	values := make([][]*Symbol, len(operands))
	args := make([]*Symbol, len(operands))
	for j, operand := range operands {
		values[j], _ = c.slotwiseValue(operand, nil, selectionValues)
		args[j] = values[j][0]
	}
	out := c.coerceSymbolForType(c.compileOperation(op.Op(), args, t), t, "whole_value_coerced")
	for j, operand := range operands {
		c.freeTemporary(operand, values[j])
	}
	return []*Symbol{out}
}

// holdsSelection reports an expression that is, or holds below its
// operators, one of a check's selections.
func holdsSelection(expr ast.Expression, selectionValues map[ast.Expression][]*Symbol) bool {
	if _, isSelection := selectionValues[expr]; isSelection {
		return true
	}
	op, isOperation := expr.(ast.Operation)
	if !isOperation {
		return false
	}
	for _, operand := range op.Operands() {
		if holdsSelection(operand, selectionValues) {
			return true
		}
	}
	return false
}

// slotwiseCheck compares a check of several slots under need, its operands
// compiled as slotwiseValue compiles them, and returns its outcome, the left
// operand slot by slot, and the bits that say which slots held; a slot no one
// needed holds neither.
func (c *Compiler) slotwiseCheck(ch *pir.Check, need []llvm.Value) ([]*Symbol, []llvm.Value) {
	left, right, rightIsLeaf := c.slotwiseOperands(ch.Expr, need, nil)
	held := c.clearedFlags("check_held.mem", len(ch.Slots))
	c.compareEach(ch.Expr, need, left, right, rightIsLeaf, held)
	return left, c.loadFlags(held, "check_held")
}

// slotwiseOperands compiles a comparison's operands under need, as
// slotwiseValue compiles them with selectionValues, and returns them, and
// whether the right one is a leaf. A left operand that is a leaf is read
// where the check ran.
func (c *Compiler) slotwiseOperands(cmp *ast.InfixExpression, need []llvm.Value, selectionValues map[ast.Expression][]*Symbol) ([]*Symbol, []*Symbol, bool) {
	left, leftIsLeaf := c.slotwiseValue(cmp.Left, need, selectionValues)
	if leftIsLeaf {
		left = c.derefSlots(left)
	}
	right, rightIsLeaf := c.slotwiseValue(cmp.Right, need, selectionValues)
	return left, right, rightIsLeaf
}

// compareEach compares each slot need names of a comparison's operands and
// stores whether it holds in held. The right operand is only compared, so it
// is released here.
func (c *Compiler) compareEach(cmp *ast.InfixExpression, need []llvm.Value, left, right []*Symbol, rightIsLeaf bool, held []llvm.Value) {
	for i := range held {
		c.withCondBranch(slotCondAt(need, i), "slot_need", func() {
			c.compareSlot(cmp.Operator, slotAt(left, i), slotAt(right, i), !rightIsLeaf, held[i])
		}, nil)
	}
	if rightIsLeaf {
		c.freeTemporary(cmp.Right, right)
	}
}

// compareSlot compares one slot's operands and stores whether the comparison
// holds in held. A right operand its own operator built, as combined says, is
// released once compared.
func (c *Compiler) compareSlot(operator string, left, right *Symbol, combined bool, held llvm.Value) {
	_, bit := c.compareScalars(operator, left, right)
	c.createStore(bit, held, Int{Width: 1})
	if combined {
		c.freeSymbolValue(right, "slot_intermediate")
	}
}

// derefSlots loads each slot that sits in memory.
func (c *Compiler) derefSlots(syms []*Symbol) []*Symbol {
	loaded := make([]*Symbol, len(syms))
	for i, sym := range syms {
		loaded[i] = c.derefIfPointer(sym, "")
	}
	return loaded
}

// sideFlags are a source's bits in memory, as loweredSource names them,
// cleared before its selection's sides part. A source of several slots runs
// under a need per slot no landing infers, so it keeps every bit; one of one
// slot keeps what its landing can't, ran inside a last and yielded where it
// can fail. align is the need of the side an align repeats its node over,
// which that side's one source, the node taken whole, stands for. supplies
// counts the suppliers of the plan the source stands for, the node's sources
// for an align and one otherwise.
type sideFlags struct {
	ran      llvm.Value
	slotRan  []llvm.Value
	yielded  []llvm.Value
	align    []llvm.Value
	supplies int
}

// flagNames names the flags of a selection's sources, which read as the kind
// of the selection a mapping takes.
type flagNames struct {
	ran     string
	yielded string
}

var (
	firstFlags = flagNames{ran: "first_side_ran", yielded: "first_yielded"}
	lastFlags  = flagNames{ran: "last_ran", yielded: "last_yielded"}
)

// lowerSelection runs a first or a last whose outcome id a mapping takes
// (plan §4) and gives each source that can supply it. A source's flags start
// false, so they read false wherever the source did not run.
func (c *Compiler) lowerSelection(id pir.OutcomeID, node pir.Node, names flagNames, tested []pir.OutcomeRef) loweredNode {
	n := pir.SlotCount(node)
	flags := c.appendSideFlags(nil, node, false, n, names)
	sources := make([]loweredSource, len(flags))
	c.lowerSupplying(node, nil, tested, "", sources, flags)
	c.loadSources(sources, flags, n, names)
	return loweredNode{id: id, sources: sources, groups: landingGroups(node)}
}

// loadSources reads into sources the flags a selection of n slots set for
// them, once it ran: where each ran, and which slots it yielded, through the
// align it sits behind.
func (c *Compiler) loadSources(sources []loweredSource, flags []sideFlags, n int, names flagNames) {
	i1 := Int{Width: 1}
	transfer := 0
	for i := range sources {
		sources[i].transfer = transfer
		transfer += flags[i].supplies
		if !flags[i].ran.IsNil() {
			sources[i].ran = c.createLoad(flags[i].ran, i1, names.ran)
		}
		if flags[i].slotRan != nil {
			sources[i].slotRan = c.loadFlags(flags[i].slotRan, names.ran+"_slot")
		}
		if flags[i].yielded != nil {
			sources[i].yielded = c.loadFlags(flags[i].yielded, names.yielded)
		}
		sources[i].yielded = c.selectionYields(flags[i], sources[i].yielded, n)
	}
}

// selectionYields is the bits that say which slots of a selection of n slots
// a source yielded, given own, its own bits: where the selection has several
// slots, an align the source stands behind repeats own over them, where the
// align's side needed each slot. Inside the one slot an align repeats, as
// for any selection of one slot, a source's yield is its own.
func (c *Compiler) selectionYields(flags sideFlags, own []llvm.Value, n int) []llvm.Value {
	if n == 1 || flags.align == nil {
		return own
	}

	needed := c.loadFlags(flags.align, "align_needed")
	yielded := make([]llvm.Value, len(needed))
	for i, bit := range needed {
		yielded[i] = c.andConds(bit, slotCondAt(own, 0), "align_yielded")
	}
	return yielded
}

// appendSideFlags adds the cleared flags of each source node supplies to a
// selection of n slots, in the order they run; inLast says node sits inside
// a last.
func (c *Compiler) appendSideFlags(flags []sideFlags, node pir.Node, inLast bool, n int, names flagNames) []sideFlags {
	switch nd := node.(type) {
	case *pir.First:
		for _, side := range nd.Sides {
			flags = c.appendSideSourceFlags(flags, side, inLast, n, names)
		}
		return flags
	case *pir.Last:
		return c.appendSideSourceFlags(flags, nd.Sides[len(nd.Sides)-1], true, n, names)
	}

	if n > 1 {
		return append(flags, sideFlags{
			ran:      c.clearedFlag(names.ran + ".mem"),
			slotRan:  c.clearedFlags(names.ran+"_slot.mem", n),
			yielded:  c.clearedFlags(names.yielded+".mem", n),
			supplies: 1,
		})
	}

	own := sideFlags{supplies: 1}
	if inLast {
		own.ran = c.clearedFlag(names.ran + ".mem")
		own.yielded = []llvm.Value{own.ran}
	}
	if node.(pir.Outcome).MayFail() {
		own.yielded = []llvm.Value{c.clearedFlag(names.yielded + ".mem")}
	}
	return append(flags, own)
}

// appendSideSourceFlags adds the flags of the sources a side supplies, as
// appendSideFlags adds a node's. The node an align repeats is taken whole, as
// one source of one slot, which yields where its own bit says, a bit it keeps
// only where it can fail, beside the align's need, a bit per slot; that need
// already says where the side ran.
func (c *Compiler) appendSideSourceFlags(flags []sideFlags, side []pir.Node, inLast bool, n int, names flagNames) []sideFlags {
	if _, isAlign := side[len(side)-1].(*pir.Align); !isAlign {
		return c.appendSideFlags(flags, side[len(side)-1], inLast, n, names)
	}

	whole := sideFlags{align: c.clearedFlags("align_need.mem", n), supplies: len(pir.SideSuppliers(side))}
	if side[len(side)-2].(pir.Outcome).MayFail() {
		whole.yielded = []llvm.Value{c.clearedFlag(names.yielded + ".mem")}
	}
	return append(flags, whole)
}

// sideSourceCount is how many sources a side supplies as its selection lowers
// them: one for an align, whose node is taken whole, and its node's otherwise.
func sideSourceCount(side []pir.Node) int {
	if _, isAlign := side[len(side)-1].(*pir.Align); isAlign {
		return 1
	}
	return nodeSourceCount(side[len(side)-1])
}

// nodeSourceCount is how many sources a node supplies as its selection lowers
// them: a first those of every side, a last its final side's, and an eval or a
// check itself.
func nodeSourceCount(node pir.Node) int {
	switch n := node.(type) {
	case *pir.First:
		total := 0
		for _, side := range n.Sides {
			total += sideSourceCount(side)
		}
		return total
	case *pir.Last:
		return sideSourceCount(n.Sides[len(n.Sides)-1])
	}
	return 1
}

// lowerSupplying runs node, whose value a mapping takes, under need into
// sources and flags, which hold its sources in the order they run. A source
// stages its value in memory named slot, which the commit reads where it
// yielded; a first or a last names its own sides'.
func (c *Compiler) lowerSupplying(node pir.Node, need []llvm.Value, tested []pir.OutcomeRef, slot string, sources []loweredSource, flags []sideFlags) {
	switch n := node.(type) {
	case *pir.First:
		c.lowerSides(n.Sides, need, tested, sources, flags)
	case *pir.Last:
		c.lowerLastSides(n.Sides, need, tested, sources, flags)
	default:
		sources[0] = c.lowerStaged(node.(pir.Supplier), need, slot, flags[0])
	}
}

// lowerSide runs a side whose value a mapping takes, as lowerSupplying runs a
// node. The node an align repeats has one slot, so it runs whole and is taken
// as one value, staged in memory named slot, which its own sources chose
// where they ran, and the align records the side's need, which says the slots
// that take the value.
func (c *Compiler) lowerSide(side []pir.Node, need []llvm.Value, tested []pir.OutcomeRef, slot string, sources []loweredSource, flags []sideFlags) {
	align, isAlign := side[len(side)-1].(*pir.Align)
	if !isAlign {
		c.lowerSupplying(side[len(side)-1], need, tested, slot, sources, flags)
		return
	}

	c.storeNeed(flags[0].align, need)
	values, yielded := c.lowerWhole(side[len(side)-2], nil, tested)
	sources[0] = loweredSource{id: align.Source, out: c.stageSlots(values, slot), yielded: yielded}
	if flags[0].yielded != nil {
		c.createStore(yielded[0], flags[0].yielded[0], Int{Width: 1})
	}
}

// storeNeed records need in flags, a bit per slot.
func (c *Compiler) storeNeed(flags, need []llvm.Value) {
	i1 := Int{Width: 1}
	for i, flag := range flags {
		c.createStore(c.trueIfNil(slotCondAt(need, i)), flag, i1)
	}
}

// lowerSides runs the first of a first's sides under need and, for the needed
// slots it left empty, the sides after it.
func (c *Compiler) lowerSides(sides [][]pir.Node, need []llvm.Value, tested []pir.OutcomeRef, sources []loweredSource, flags []sideFlags) {
	k := sideSourceCount(sides[0])
	c.lowerSide(sides[0], need, tested, "first_side.mem", sources[:k], flags[:k])
	if len(sides) == 1 {
		return
	}

	failed := c.notBits(c.sideYielded(sides[0], sources[:k], flags[:k]), "first_failed")
	c.withNeed(c.narrowNeeded(need, failed, len(need)), "first_fallback", func(inner []llvm.Value) {
		c.lowerSides(sides[1:], inner, tested, sources[k:], flags[k:])
	})
}

// sideYielded is the bits that say which slots the side of a first that just
// ran yielded: an eval's or a check's own, and for a last, whose sources ran
// on paths of their own, whether the flag of any of them is set, as the last's
// slots see it.
func (c *Compiler) sideYielded(side []pir.Node, sources []loweredSource, flags []sideFlags) []llvm.Value {
	last, isLast := side[len(side)-1].(*pir.Last)
	if !isLast {
		return sources[0].yielded
	}

	n := len(last.Types)
	yielded := c.selectionYields(flags[0], c.loadFlags(flags[0].yielded, "last_yielded"), n)
	for _, own := range flags[1:] {
		for i, bit := range c.selectionYields(own, c.loadFlags(own.yielded, "last_yielded"), n) {
			yielded[i] = c.builder.CreateOr(yielded[i], bit, "last_any_yielded")
		}
	}
	return yielded
}

// lowerLastSides runs the first of a last's sides under need and, for the
// needed slots it yielded, the sides after it (plan §4). A side before the
// final one is only tested, and the final one supplies the last's value.
func (c *Compiler) lowerLastSides(sides [][]pir.Node, need []llvm.Value, tested []pir.OutcomeRef, sources []loweredSource, flags []sideFlags) {
	if len(sides) == 1 {
		c.lowerSide(sides[0], need, tested, "last_side.mem", sources, flags)
		return
	}

	held := c.lowerTestedSide(sides[0], need, tested)
	c.withNeed(c.narrowNeeded(need, held, len(need)), "last_next", func(inner []llvm.Value) {
		c.lowerLastSides(sides[1:], inner, tested, sources, flags)
	})
}

// lowerStaged runs an eval or a check inside a first or a last under need,
// stages its value in memory named slot, and sets the flags it has: that it
// ran, that each slot did where need held, and whether each slot yielded,
// which only a needed one can.
func (c *Compiler) lowerStaged(sup pir.Supplier, need []llvm.Value, slot string, flags sideFlags) loweredSource {
	i1 := Int{Width: 1}
	src := c.lowerSource(sup, need)
	src.out = c.stageSlots(src.out, slot)

	if !flags.ran.IsNil() {
		c.createStore(llvm.ConstInt(c.mapToLLVMType(i1), 1, false), flags.ran, i1)
	}
	if flags.slotRan == nil {
		if len(src.yielded) == 1 {
			c.createStore(src.yielded[0], flags.yielded[0], i1)
		}
		return src
	}

	c.storeNeed(flags.slotRan, need)
	for i, flag := range flags.yielded {
		c.createStore(c.trueIfNil(c.andConds(slotCondAt(need, i), slotCondAt(src.yielded, i), "slot_yielded")), flag, i1)
	}
	return src
}

// stageSlots stages each slot value in memory named slot, so the commit reads
// it where its source yielded.
func (c *Compiler) stageSlots(out []*Symbol, slot string) []*Symbol {
	staged := make([]*Symbol, len(out))
	for i, sym := range out {
		mem := c.createEntryBlockAlloca(c.mapToLLVMType(sym.Type), slot)
		c.createStore(sym.Val, mem, sym.Type)
		staged[i] = &Symbol{Val: mem, Type: Ptr{Elem: sym.Type}}
	}
	return staged
}

// trueIfNil is bit, or true where bit is nil, as a slot with no condition is.
func (c *Compiler) trueIfNil(bit llvm.Value) llvm.Value {
	if bit.IsNil() {
		return llvm.ConstInt(c.mapToLLVMType(Int{Width: 1}), 1, false)
	}
	return bit
}

// clearedFlag allocates a bit of memory that reads false until a path sets it.
func (c *Compiler) clearedFlag(name string) llvm.Value {
	i1 := Int{Width: 1}
	flag := c.createEntryBlockAlloca(c.mapToLLVMType(i1), name)
	c.createStore(llvm.ConstInt(c.mapToLLVMType(i1), 0, false), flag, i1)
	return flag
}

// clearedFlags allocates n bits as clearedFlag does.
func (c *Compiler) clearedFlags(name string, n int) []llvm.Value {
	flags := make([]llvm.Value, n)
	for i := range flags {
		flags[i] = c.clearedFlag(name)
	}
	return flags
}

// loadFlags reads each flag.
func (c *Compiler) loadFlags(flags []llvm.Value, name string) []llvm.Value {
	bits := make([]llvm.Value, len(flags))
	for i, flag := range flags {
		bits[i] = c.createLoad(flag, Int{Width: 1}, name)
	}
	return bits
}

// groupYielded is the bit that says whether the slots of group yielded: some
// source's did. It is nil when the last one always yields.
func (c *Compiler) groupYielded(n loweredNode, group []int) llvm.Value {
	yielded := slotCondAt(n.sources[len(n.sources)-1].yielded, group[0])
	if yielded.IsNil() {
		return yielded
	}
	for _, src := range n.sources[:len(n.sources)-1] {
		yielded = c.builder.CreateOr(slotCondAt(src.yielded, group[0]), yielded, "first_any_yielded")
	}
	return yielded
}

// freshSlot is the memory of a target the statement introduces, before the
// statement names it, and the zero it holds where a mapping may leave it
// unwritten.
type freshSlot struct {
	name string
	t    Type
	mem  llvm.Value
	zero *Symbol
}

// backBranchedTargets gives every binding whose mapping lands on one path of
// several storage that all of them reach. A binding a skip can leave alone
// moves to memory when it exists, and a fresh one starts at its zero, the
// value it holds where its mapping did not commit. A first's binding takes its
// value on the path of the side that yielded, so it sits in memory too. The
// fresh bindings' memory is returned unnamed, for nameFreshTargets.
func (c *Compiler) backBranchedTargets(plan *pir.AssignPlan) []freshSlot {
	var fresh []freshSlot
	for _, m := range plan.Commit {
		if m.Target.Kind == pir.DiscardTarget {
			continue
		}

		branched := len(m.Transfers) > 1
		switch {
		case m.OnSkip == pir.ZeroOnSkip:
			slot := c.newFreshSlot(m.Target)
			slot.zero = c.makeZeroValue(slot.t)
			c.createStore(slot.zero.Val, slot.mem, slot.t)
			fresh = append(fresh, slot)
		case branched && m.Target.Fresh:
			fresh = append(fresh, c.newFreshSlot(m.Target))
		case m.OnSkip == pir.KeepOnSkip || branched:
			c.promoteExistingSym(m.Target.Name)
		}
	}
	return fresh
}

// newFreshSlot allocates memory nothing has written yet for a fresh target.
func (c *Compiler) newFreshSlot(target pir.Target) freshSlot {
	t := target.Type.(Type)
	return freshSlot{name: target.Name, t: t, mem: c.createEntryBlockAlloca(c.mapToLLVMType(t), target.Name+".mem")}
}

// nameFreshTargets binds each fresh target's name to its memory, once the
// statement's values have run. A commit replaces the zero a slot holds, so
// the zero joins replaced.
func (c *Compiler) nameFreshTargets(fresh []freshSlot, replaced map[string]*Symbol) {
	for _, slot := range fresh {
		Put(c.Scopes, slot.name, &Symbol{Val: slot.mem, Type: Ptr{Elem: slot.t}})
		if slot.zero != nil {
			replaced[slot.name] = slot.zero
		}
	}
}

// landGroup commits the slots of group of a node's outcome. Where its sources'
// yields decide the value and every mapping stores their values as they are,
// each mapping is one store of the value they select, so nothing branches;
// otherwise each source lands on a path of its own, which for one source that
// always yields is just its store.
func (c *Compiler) landGroup(plan *pir.AssignPlan, n loweredNode, group []int) {
	if !choosesSource(n, group) || !selectsGroup(plan, n, group) {
		c.landSources(plan, n, group, 0)
		return
	}
	for _, m := range plan.Commit {
		if landsIn(m, n.id, group) {
			c.storeValue(m.Target.Name, c.selectedValue(n, m), false)
		}
	}
}

// choosesSource reports a group whose value a source's yield decides: one of
// several sources, or the one where it can fail.
func choosesSource(n loweredNode, group []int) bool {
	return len(n.sources) > 1 || !slotCondAt(n.sources[0].yielded, group[0]).IsNil()
}

// selectsGroup reports a group of slots of n's outcome that lands by one
// select per mapping: every mapping of it stores an unmanaged value, which
// leaves nothing to release where it failed, and a binding that takes back
// its own value where no source yielded holds what it held.
func selectsGroup(plan *pir.AssignPlan, n loweredNode, group []int) bool {
	for _, m := range plan.Commit {
		if !landsIn(m, n.id, group) {
			continue
		}
		for _, transfer := range m.Transfers {
			if transfer != pir.Store {
				return false
			}
		}
	}
	return true
}

// landsIn reports a mapping that commits a slot of group of outcome id to a
// binding.
func landsIn(m pir.Mapping, id pir.OutcomeID, group []int) bool {
	return m.Outcome.Outcome == id && m.Target.Kind != pir.DiscardTarget && slices.Contains(group, m.Outcome.Slot)
}

// selectedValue is the value mapping m takes from n's sources: the first
// one's that yielded its slot, and, where the mapping may skip, the binding's
// own where none did. A source that did not run left its memory unwritten,
// which no select then takes.
func (c *Compiler) selectedValue(n loweredNode, m pir.Mapping) *Symbol {
	slot := m.Outcome.Slot
	last := n.sources[len(n.sources)-1]
	value := c.derefIfPointer(slotAt(last.out, slot), "commit_value")
	if yielded := slotCondAt(last.yielded, slot); !yielded.IsNil() && m.OnSkip != pir.NoSkipPolicy {
		binding, _ := Get(c.Scopes, m.Target.Name)
		held := c.derefIfPointer(binding, "commit_held")
		value = &Symbol{Val: c.builder.CreateSelect(yielded, value.Val, held.Val, "commit_select"), Type: value.Type}
	}
	for k := len(n.sources) - 2; k >= 0; k-- {
		other := c.derefIfPointer(slotAt(n.sources[k].out, slot), "commit_value")
		value = &Symbol{Val: c.builder.CreateSelect(slotCondAt(n.sources[k].yielded, slot), other.Val, value.Val, "commit_select"), Type: value.Type}
	}
	return value
}

// landSources commits the slots of group of a node's outcome from the first of
// its sources, from index i on, whose slots yielded, and releases what each
// one before it built for them.
func (c *Compiler) landSources(plan *pir.AssignPlan, n loweredNode, group []int, i int) {
	src := n.sources[i]
	c.withCondBranch(slotCondAt(src.yielded, group[0]), "assign_write", func() {
		c.commitSource(plan, n, group, i)
	}, func() {
		c.dropRanSlots(plan.Skipped, src, group, "temp_free")
		if i+1 < len(n.sources) {
			c.landSources(plan, n, group, i+1)
		}
	})
}

// commitSource lands the mappings of the slots of group of n's outcome with
// the values source i supplies, loaded where they sit in memory.
func (c *Compiler) commitSource(plan *pir.AssignPlan, n loweredNode, group []int, i int) {
	for _, m := range plan.Commit {
		if !landsIn(m, n.id, group) {
			continue
		}
		value := c.derefIfPointer(slotAt(n.sources[i].out, m.Outcome.Slot), "commit_value")
		c.storeValue(m.Target.Name, value, m.Transfers[n.sources[i].transfer] == pir.Copy)
	}
}

// dropUnneeded releases each slot of n's sources that a node built with its
// others where its context did not need it: where the node ran and the slot
// did not.
func (c *Compiler) dropUnneeded(plan *pir.AssignPlan, n loweredNode) {
	for _, src := range n.sources {
		for _, ref := range plan.Unneeded {
			if ref.Outcome != src.id {
				continue
			}
			idle := c.builder.CreateNot(src.ranAt(ref.Slot), "slot_idle")
			c.withCondBranch(c.builder.CreateAnd(src.ran, idle, "unneeded"), "unneeded", func() {
				c.freeSymbolValue(src.out[ref.Slot], "unneeded_free")
			}, nil)
		}
	}
}

// dropDiscarded releases what n's sources built for `_`, from index i on, each
// where it built it. A source after one that yields as a whole runs only where
// that one failed, while one after a source that yields slot by slot runs
// under its own bits.
func (c *Compiler) dropDiscarded(plan *pir.AssignPlan, n loweredNode, i int) {
	c.dropBuiltSlots(plan.Discarded, n.sources[i], "discard")
	if !discardsAny(plan, n.sources[i+1:]) {
		return
	}
	if len(n.sources[i].yielded) > 1 {
		c.dropDiscarded(plan, n, i+1)
		return
	}
	c.withCondBranch(c.builder.CreateNot(n.sources[i].yielded[0], "discard_failed"), "discard_fallback", func() {
		c.dropDiscarded(plan, n, i+1)
	}, nil)
}

// discardsAny reports whether the plan discards an owned slot of one of the
// sources.
func discardsAny(plan *pir.AssignPlan, sources []loweredSource) bool {
	for _, ref := range plan.Discarded {
		for _, src := range sources {
			if ref.Outcome == src.id {
				return true
			}
		}
	}
	return false
}

// dropRanSlots releases the slots of src that refs names among those behind
// the slots of group, where they ran.
func (c *Compiler) dropRanSlots(refs []pir.OutcomeRef, src loweredSource, group []int, loadName string) {
	own := sourceSlots(src, group)
	if !namesSlots(refs, src.id, own) {
		return
	}
	c.withCondBranch(src.ranAt(group[0]), "ran", func() {
		c.dropSourceSlots(refs, src, own, loadName)
	}, nil)
}

// dropBuiltSlots releases the slots of src that refs names, each where it was
// built: wherever src ran, for a node that builds its slots together or ran
// every slot with it, and where the slot ran, for any other.
func (c *Compiler) dropBuiltSlots(refs []pir.OutcomeRef, src loweredSource, loadName string) {
	own := sourceSlots(src, nil)
	if !namesSlots(refs, src.id, own) {
		return
	}
	if src.together || src.slotRan == nil {
		c.withCondBranch(src.ran, "ran", func() {
			c.dropSourceSlots(refs, src, own, loadName)
		}, nil)
		return
	}
	for _, slot := range own {
		c.withCondBranch(src.ranAt(slot), "ran", func() {
			c.dropSourceSlots(refs, src, []int{slot}, loadName)
		}, nil)
	}
}

// sourceSlots lists the slots of src's own outcome behind the selection slots
// of group, every one where group is nil: slot by slot, or the one slot an
// align repeats.
func sourceSlots(src loweredSource, group []int) []int {
	if len(src.out) == 1 {
		return []int{0}
	}
	if group != nil {
		return group
	}
	all := make([]int, len(src.out))
	for i := range all {
		all[i] = i
	}
	return all
}

// namesSlots reports whether refs names one of the slots of outcome id.
func namesSlots(refs []pir.OutcomeRef, id pir.OutcomeID, slots []int) bool {
	for _, ref := range refs {
		if ref.Outcome == id && slices.Contains(slots, ref.Slot) {
			return true
		}
	}
	return false
}

// dropSourceSlots releases the slots of src that refs names among slots.
func (c *Compiler) dropSourceSlots(refs []pir.OutcomeRef, src loweredSource, slots []int, loadName string) {
	for _, ref := range refs {
		if ref.Outcome == src.id && slices.Contains(slots, ref.Slot) {
			c.freeSymbolValue(src.out[ref.Slot], loadName)
		}
	}
}

// dropReplaced releases what the mappings of the slots of group of outcome id
// replaced.
func (c *Compiler) dropReplaced(plan *pir.AssignPlan, id pir.OutcomeID, group []int, replaced map[string]*Symbol) {
	for _, m := range plan.Commit {
		if m.Outcome.Outcome != id || !slices.Contains(group, m.Outcome.Slot) {
			continue
		}
		if old, held := replaced[m.Target.Name]; held {
			c.freeSymbolValue(old, "old_assign")
		}
	}
}

// lowerPrintPlan implements a print plan (plan §3) and decides nothing
// itself. How the line is assembled is the backend's choice: each argument is
// formatted where it is evaluated, and one write prints the line.
func (c *Compiler) lowerPrintPlan(plan *pir.PrintPlan) {
	c.pushStmtCtx()
	defer c.popStmtCtx()

	var formatStr string
	var args []llvm.Value
	var toFree []llvm.Value
	for _, arg := range plan.Args {
		if arg.Literal != nil {
			c.appendPrintLiteral(arg.Literal, &formatStr, &args, &toFree)
			continue
		}
		c.appendPrintOutcome(plan.Evals[arg.Outcome], &formatStr, &args, &toFree)
	}

	c.writePrintLine(formatStr, args, toFree)
}

// appendPrintOutcome evaluates one argument and adds its slots to the line.
// The invocation releases each owned slot it took: a string after the write,
// which reads it, and any other value once it is formatted.
func (c *Compiler) appendPrintOutcome(ev *pir.Eval, formatStr *string, args *[]llvm.Value, toFree *[]llvm.Value) {
	syms := c.compileExpression(ev.Expr, nil)
	loaded := make([]*Symbol, len(syms))
	for i, sym := range syms {
		loaded[i] = c.derefIfPointer(sym, "print_deref")
		owned := ev.Slots[i].Ownership == pir.Owned
		c.appendPrintSymbol(loaded[i], ev.Expr.Tok(), owned && loaded[i].Type.Kind() == StrKind, formatStr, args, toFree)
	}

	for i, sym := range syms {
		if ev.Slots[i].Ownership == pir.Owned && loaded[i].Type.Kind() != StrKind {
			c.freeSymbolValue(sym, "temp_free")
		}
	}
}
