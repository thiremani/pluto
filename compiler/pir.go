package compiler

import (
	"fmt"
	"slices"
	"strings"

	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/pir"
	"github.com/thiremani/pluto/token"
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
// decides yet. A check with a first selection or an && below its operators
// still holds no heap value until Step 2b; checked-eval selections may feed
// heap-valued checks.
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
	if pir.CheckHoldsLogical(cmp) && !c.unmanaged(cmp.Left, types) {
		return false
	}
	return !c.repeatsOwned(cmp.Left, len(types))
}

// planOperandEligible admits an operand of a check: an expression an eval
// takes, an || that is one of the check's selections, an && the check takes
// apart, or an operator over such operands, which the check's own work
// applies to its selections' values. An || or an && plans
// as a side admits one whose value a mapping takes, supplying only unmanaged
// slots: the check reads an ||'s value and releases nothing of it, and admits
// an &&'s final side, which its own work runs, on the same terms.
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
	for _, side := range ast.LogicalSides(expr, token.SYM_COND_OR) {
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
	sides := ast.LogicalSides(expr, token.SYM_COND_AND)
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
		sides := ast.LogicalSides(expr, token.SYM_COND_AND)
		return c.suppliedValues(sides[len(sides)-1])
	}
	if _, isOr := ast.IsLogicalOr(expr); isOr {
		var values []ast.Expression
		for _, side := range ast.LogicalSides(expr, token.SYM_COND_OR) {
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

// exprMayFail reports whether the node buildNode plans expr as can fail to
// yield, as its pir.Outcome.MayFail will say, so check selections can be
// ordered failing-first before outcome IDs are assigned.
func (c *Compiler) exprMayFail(expr ast.Expression) bool {
	if _, isOr := ast.IsLogicalOr(expr); isOr {
		sides := ast.LogicalSides(expr, token.SYM_COND_OR)
		return c.exprMayFail(sides[len(sides)-1])
	}
	if _, isAnd := ast.IsLogicalAnd(expr); isAnd {
		return true
	}
	if c.scalarComparison(expr) {
		return true
	}
	return pir.EvalMayFail(expr)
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
// effective storage: a named array's string element is borrowed from the
// array, and a name's own heap value is borrowed whole.
func (c *Compiler) planSlot(expr ast.Expression, t Type) pir.Slot {
	if read, isRead := expr.(*ast.ArrayRangeExpression); isRead && t.Kind() == StrKind {
		if array, named := read.Array.(*ast.Identifier); named {
			return pir.Slot{Type: t, Ownership: pir.Borrowed, Owner: array.Value}
		}
	}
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
		return pir.Slot{Type: t, Ownership: pir.Borrowed, Owner: ident.Value, Whole: true}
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
// eval, and the conjuncts of an && are the sides of a last with no value in
// each of the final one's slots, each side before it folding into one bit. It
// returns no nodes for a statement without a gate.
func (c *Compiler) buildCondition(conds []ast.Expression) ([]pir.Node, pir.OutcomeID) {
	if len(conds) == 0 {
		return nil, 0
	}

	if len(conds) > 1 {
		n := len(c.ExprCache[key(c.FuncNameMangled, conds[len(conds)-1])].OutTypes)
		last := c.buildLast(conds, slices.Repeat([]pir.Type{pir.NoValue{}}, n), 0, 1, true)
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
		return []pir.Node{c.buildLast(ast.LogicalSides(expr, token.SYM_COND_AND), c.planTypes(expr), result, sideStart, false)}
	}
	if _, isOr := ast.IsLogicalOr(expr); isOr {
		return []pir.Node{c.buildFirst(expr, result, sideStart)}
	}
	if c.scalarComparison(expr) {
		return c.buildCheck(expr.(*ast.InfixExpression), id)
	}
	return c.buildEval(expr, id)
}

// buildLast plans sides as one last of types whose outcome is result, its own
// sides starting at sideStart; result is pir.NoOutcome for a last that is a
// side of a first, which binds none. Its final side pairs with types where
// they have a value; a side before it gates them, or folds into one bit in
// the last a gate takes, as gateList says this one is.
func (c *Compiler) buildLast(sides []ast.Expression, types []pir.Type, result, sideStart pir.OutcomeID, gateList bool) *pir.Last {
	last := &pir.Last{Result: result, Types: types, Sides: make([][]pir.Node, len(sides))}
	next := sideStart
	final := len(sides) - 1
	for i, side := range sides {
		var pairWith []pir.Type
		if i == final && pir.HasValue(types) {
			pairWith = types
		}
		last.Sides[i] = c.buildSide(side, next, pairWith, gateList && i < final)
		next += sideOutcomes(last.Sides[i])
	}
	return last
}

// buildFirst plans the || expr as one first whose outcome is result, its own
// sides starting at sideStart, each pairing with its slots where they have a
// value; result is pir.NoOutcome for a first that is a side of a last, which
// binds none.
func (c *Compiler) buildFirst(expr ast.Expression, result, sideStart pir.OutcomeID) *pir.First {
	sides := ast.LogicalSides(expr, token.SYM_COND_OR)
	first := &pir.First{Result: result, Types: c.planTypes(expr), Sides: make([][]pir.Node, len(sides))}
	var pairWith []pir.Type
	if pir.HasValue(first.Types) {
		pairWith = first.Types
	}

	next := sideStart
	for i, side := range sides {
		first.Sides[i] = c.buildSide(side, next, pairWith, false)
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

// buildCheck plans the comparison cmp as the nodes of a region from id on:
// failing selections first in source order, then non-failing || selections in
// source order, each binding its subtree's root outcome, then one check whose
// outcome is its left operand, slot by slot, an &&'s final side standing in
// place of the && (pir.CheckSelections).
func (c *Compiler) buildCheck(cmp *ast.InfixExpression, id pir.OutcomeID) []pir.Node {
	held := pir.CheckSelections(cmp)
	ordered := make([]pir.SelectionRef, 0, len(held))
	for _, sel := range held {
		if c.exprMayFail(sel.Expr) {
			ordered = append(ordered, sel)
		}
	}
	for _, sel := range held {
		if !c.exprMayFail(sel.Expr) {
			ordered = append(ordered, sel)
		}
	}

	nodes, refs, next := c.buildSelections(ordered, id)
	types := c.ExprCache[key(c.FuncNameMangled, cmp)].OutTypes
	check := &pir.Check{Result: next, Expr: cmp, Slots: make([]pir.Slot, len(types)), Selections: refs}
	for slot, t := range types {
		check.Slots[slot] = c.planSlot(ast.LastAndOperand(cmp.Left), t)
	}
	return append(nodes, check)
}

// buildEval plans expr as the nodes of a region from id on: any checked reads
// below its operators, range bounds, or read operands first in source order,
// then one eval.
func (c *Compiler) buildEval(expr ast.Expression, id pir.OutcomeID) []pir.Node {
	nodes, refs, next := c.buildSelections(pir.EvalSelections(expr), id)
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	_, isRead := expr.(*ast.ArrayRangeExpression)
	ev := &pir.Eval{Result: next, Expr: expr, Slots: make([]pir.Slot, len(info.OutTypes)), Selections: refs, Checked: isRead}
	for slot, t := range info.OutTypes {
		ev.Slots[slot] = c.planSlot(expr, t)
	}
	return append(nodes, ev)
}

// buildSelections builds each selection in order starting at id, recording
// each subtree's root outcome ID (its last emitted node) in refs.
func (c *Compiler) buildSelections(sels []pir.SelectionRef, id pir.OutcomeID) ([]pir.Node, []pir.SelectionRef, pir.OutcomeID) {
	var nodes []pir.Node
	var refs []pir.SelectionRef
	for _, sel := range sels {
		selNodes := c.buildNode(sel.Expr, id, true)
		sel.Outcome = id + sideOutcomes(selNodes[:len(selNodes)-1])
		nodes = append(nodes, selNodes...)
		refs = append(refs, sel)
		id += sideOutcomes(selNodes)
	}
	return nodes, refs, id
}

// planTypes lists the solved type of each slot of expr, as a plan carries it:
// a slot with no value as pir's own.
func (c *Compiler) planTypes(expr ast.Expression) []pir.Type {
	solved := c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes
	types := make([]pir.Type, len(solved))
	for i, t := range solved {
		types[i] = t
		if _, none := t.(NoValue); none {
			types[i] = pir.NoValue{}
		}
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

		nodes := c.buildEval(expr, pir.OutcomeID(len(plan.Evals)))
		ev := nodes[len(nodes)-1].(*pir.Eval)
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
