// Package pir models one Pluto statement as a typed execution plan
// (docs/Pluto IR Plan.md): source-level execution decisions, never LLVM
// values or storage. The compiler package owns the builder and the lowerer;
// pir owns the nodes, ownership elaboration, validation, and rendering.
package pir

import (
	"slices"

	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/token"
)

// Type is the Pluto type of an outcome; pir treats a type as its name.
type Type interface {
	String() string
}

// NoValue is the type of each slot of a first or a last that is only tested,
// a condition or a side before an &&'s final one, and of no other node:
// nothing reads its value, so its sides need not agree on a type, and one of
// one slot needs no align.
type NoValue struct{}

func (NoValue) String() string { return "no value" }

// HasValue reports whether a node of types has a value: none of its slots is
// NoValue.
func HasValue(types []Type) bool { return !slices.Contains(types, Type(NoValue{})) }

// OutcomeID identifies one node's result (%t<N>); IDs are dense in execution
// order.
type OutcomeID int

// NoOutcome is the result of a first or a last that binds none: one nested as
// a side of the other, which nothing names. Its value is taken through the
// outcome of the selection around it, so its name would be a name nothing
// could reference, and it has none.
const NoOutcome OutcomeID = -1

// Ownership is an outcome slot's annotation (plan §8).
type Ownership int

const (
	// Unmanaged is a trivial value: copied freely, never released.
	Unmanaged Ownership = iota
	// Owned holds heap state the plan must consume or release exactly once.
	Owned
	// Borrowed views state a binding owns; Slot.Owner names that binding.
	Borrowed
)

// Slot is one output of an eval or a check. Type is the solver's semantic type;
// Ownership follows the value's effective storage, which may hold heap state
// the type does not show (an empty reset backed by a typed array).
type Slot struct {
	Type      Type
	Ownership Ownership
	Owner     string // the borrowed-from binding; empty unless Borrowed
	// Whole says a borrow views all of Owner's value, not a part of it.
	// Only a whole borrow can take Owner's old value where Owner is replaced.
	Whole bool
}

// Eval evaluates one solved source expression; the builder splits out
// anything that affects evaluation strategy before an expression lands here.
// What it reads through its operators is split out as its Selections, as a
// check's is (Check); when Checked holds, Expr itself is a checked access,
// whose bounds this node tests and whose array and index hold its selections.
type Eval struct {
	Result     OutcomeID
	Expr       ast.Expression
	Slots      []Slot // one entry per output slot
	Selections []SelectionRef

	// Checked says Expr is an access that needs a bounds check (plan §9).
	// What a failed one does is no fact of the node: its place in the plan
	// says whether a fallback follows it or its outcome skips.
	Checked bool
}

// MayFail reports an eval a failed check can keep from yielding: a checked
// read of its own, or one of its selections, the ones that can fail coming
// first.
func (ev *Eval) MayFail() bool {
	return ev.Checked || len(ev.Selections) > 0 && ExprMayFail(ev.Selections[0].Expr)
}

// First is an || (plan §4), in value position or over a gate's conditions:
// each slot takes the first side that yields it, a side after the first
// running for the needed slots still empty. A side is a region whose last
// node is its value: an eval, a check, a last (an && binding no outcome), or
// an align repeating the side's node of one slot. A chain of || is one First,
// whose sides take the IDs after Result, or the next ones where it has none.
type First struct {
	Result OutcomeID
	Types  []Type
	Sides  [][]Node
}

// MayFail reports a first whose last side may fail, when no side yields.
func (f *First) MayFail() bool { return sideMayFail(f.last()) }

// last returns the side no fallback follows, whose failure is the first's own.
func (f *First) last() []Node { return f.Sides[len(f.Sides)-1] }

// Last is an && chain (plan §4), numbered as a First: each slot yields its
// final side's where every side yielded it, a side after the first running for
// the needed slots held so far. A side is a region as a First's, a first in
// place of a last. One before the final is only tested, with the last's slots
// or one gating all; in the last a gate takes, an all folds one of several into
// one bit. An && below an operator is none: its sides are selections (Check).
type Last struct {
	Result OutcomeID
	Types  []Type
	Sides  [][]Node
}

// MayFail reports a last that can fail to yield: every one, since a side
// before its final one may not yield.
func (l *Last) MayFail() bool { return true }

// final returns the side whose outcome is the last's own.
func (l *Last) final() []Node { return l.Sides[len(l.Sides)-1] }

// Align repeats the one slot of Source, the node just before it in its side,
// over Types: a side of one slot in a selection of several (plan §4). It
// builds nothing, and fails where its source does.
type Align struct {
	Result OutcomeID
	Types  []Type
	Source OutcomeID
}

// All yields one bit, where every slot of Source, the node just before it in
// its side, yielded, and has no value: it ends a side of several slots before
// a next in the last a gate takes, so the next side runs only where the whole
// side held (plan §4). It fails where its source does.
type All struct {
	Result OutcomeID
	Source OutcomeID
}

// sideMayFail reports a side whose value may fail to yield: its value node,
// or the node an align or an all repeats or folds.
func sideMayFail(side []Node) bool {
	return side[sourceIndex(side)].(Outcome).MayFail()
}

// sideValue returns the node whose value is the side's own: its last.
func sideValue(side []Node) Node { return side[len(side)-1] }

// sourceIndex returns where a side's source sits: the node an align repeats
// or an all folds, or the side's own value. The nodes before it are its
// selections, whose values it reads.
func sourceIndex(side []Node) int {
	switch sideValue(side).(type) {
	case *Align, *All:
		return len(side) - 2
	}
	return len(side) - 1
}

// Check evaluates one comparison (plan §4): its outcome is the left operand,
// and a slot yields where every selection yielded it and the comparison holds.
// Where neither a mapping nor another node takes its value, it is only tested.
// Selections that can fail run first, each for the slots the ones before it
// yielded, and the others where the operands spell them. An && there gives its
// final side's value; its other sides are selections or work nothing reads.
type Check struct {
	Result     OutcomeID
	Expr       *ast.InfixExpression
	Slots      []Slot
	Selections []SelectionRef
}

// SelectionRef is one of an eval's or check's selections: an operand subtree
// (an ||, a comparison, or a checked read) whose value the node that binds
// Outcome computes. Tested says its reader only tests it, reading no value of
// it: a side before an &&'s final one.
type SelectionRef struct {
	Expr    ast.Expression
	Outcome OutcomeID
	Tested  bool
}

// Selections lists the selections that the eval or check of expr reads, with
// no outcome, in the order they run (plan §3): those that can fail and do no
// work, those that can fail and do some, then the ||s that cannot fail, each
// group in source order. In an &&, one that can fail waits for working ones in
// the sides before it.
func Selections(expr ast.Expression) []SelectionRef {
	operands := operatorOperands(expr)
	if read, isRead := expr.(*ast.ArrayRangeExpression); isRead {
		// This node reads the array and index. A nested read has its own node.
		operands = []ast.Expression{read.Array, read.Range}
	}

	parts := appendParts(nil, operands...)
	if len(parts) == 0 {
		return nil
	}
	if len(parts) == 1 && isSelection(parts[0]) {
		return []SelectionRef{{Expr: parts[0]}} // one alone needs no sorting
	}

	order := runOrder{turns: make([][]SelectionRef, 1)}
	placeParts(&order, parts, 0, false)
	return slices.Concat(append(order.turns, order.neverFail)...)
}

// runOrder holds selections by when they run: turn after turn, then neverFail.
// Those that do no work share the first turn. One that does some opens a turn of
// its own, which the sides after it in an && join. So (Loud(1) > 0 && n > 0) +
// (a > 0) has the turns [a > 0] and [Loud(1) > 0, n > 0]. Every level of a
// nested && adds to the same lists, so none sorts again what the levels below it
// hold.
type runOrder struct {
	turns     [][]SelectionRef
	neverFail []SelectionRef
}

// appendParts adds the conditions and index reads that exprs are, or hold below
// their operators, in source order.
func appendParts(parts []ast.Expression, exprs ...ast.Expression) []ast.Expression {
	for _, expr := range exprs {
		if IsCondition(expr) || IsRead(expr) {
			parts = append(parts, expr)
		} else {
			parts = appendParts(parts, operatorOperands(expr)...)
		}
	}
	return parts
}

// placeParts adds the selections that parts are or hold to order, those that do
// no work to the given turn. othersMayFail says that something beside parts can
// fail too.
func placeParts(order *runOrder, parts []ast.Expression, turn int, othersMayFail bool) {
	// Where only one part can fail, it runs first whether it does work or not,
	// and asking DoesWork would walk a nested read again at every level.
	mayFailParts := 0
	for _, part := range parts {
		if ExprMayFail(part) {
			mayFailParts++
		}
	}

	for _, part := range parts {
		placeSides(order, ast.LogicalSides(part, token.SYM_COND_AND), turn, othersMayFail || mayFailParts > 1)
	}
}

// placeSides does the same for the sides of an &&, where any other part is its
// own single side. The last side gives the value. An earlier one that is a
// selection itself is only tested.
func placeSides(order *runOrder, sides []ast.Expression, turn int, othersMayFail bool) {
	for i, side := range sides {
		turnsBefore := len(order.turns)
		sel := SelectionRef{Expr: side, Tested: i < len(sides)-1}
		switch {
		case !isSelection(side):
			placeParts(order, appendParts(nil, side), turn, othersMayFail)
		case !ExprMayFail(side):
			order.neverFail = append(order.neverFail, sel)
		case othersMayFail && DoesWork(side):
			order.turns = append(order.turns, []SelectionRef{sel})
		default:
			order.turns[turn] = append(order.turns[turn], sel)
		}

		openedTurn := len(order.turns) > turnsBefore
		if openedTurn {
			turn = len(order.turns) - 1 // the later sides wait for this one's work
		}
	}
}

// DoesWork reports an expression that holds a call, a ⊕, an array literal, or
// a divide that can stop: what can print or stop the program, which a failed
// check that does none can skip.
func DoesWork(expr ast.Expression) bool {
	switch e := expr.(type) {
	case *ast.CallExpression, *ast.ArrayLiteral:
		return true
	case *ast.InfixExpression:
		return e.Operator == token.SYM_CONCAT || MayStop(e) || DoesWork(e.Left) || DoesWork(e.Right)
	case *ast.ArrayRangeExpression:
		return DoesWork(e.Array) || DoesWork(e.Range)
	}
	return slices.ContainsFunc(ast.ExprChildren(expr), DoesWork)
}

// MayStop reports a ÷ or % whose divisor may be zero.
func MayStop(expr ast.Expression) bool {
	in, isInfix := expr.(*ast.InfixExpression)
	return isInfix && (in.Operator == token.SYM_QUO || in.Operator == token.SYM_MOD) && mayBeZero(in.Right)
}

// mayBeZero reports an expression that can be zero when it runs: a literal 0,
// under any signs, or one that is no number literal.
func mayBeZero(expr ast.Expression) bool {
	switch e := expr.(type) {
	case *ast.IntegerLiteral:
		return e.Value == 0
	case *ast.FloatLiteral:
		return e.Value == 0
	case *ast.PrefixExpression:
		if e.Operator == token.SYM_ADD || e.Operator == token.SYM_SUB {
			return mayBeZero(e.Right)
		}
	}
	return true
}

// ExprMayFail reports whether the node that plans expr can fail to yield, as
// that node's MayFail says in a valid plan: a comparison, an && and a checked
// read always can, an || where its last side can, and any other operator where
// one of its operands can.
func ExprMayFail(expr ast.Expression) bool {
	if _, isAnd := ast.IsLogicalAnd(expr); isAnd || IsRead(expr) || isComparison(expr) {
		return true
	}
	if or, isOr := ast.IsLogicalOr(expr); isOr {
		return ExprMayFail(or.Right) // the last side, or a chain that ends with it
	}

	// Each level of a nested || walks all the levels below it again, so this
	// reads the operands in place: operatorOperands would allocate a list.
	switch e := expr.(type) {
	case *ast.PrefixExpression:
		return ExprMayFail(e.Right)
	case *ast.InfixExpression:
		return ExprMayFail(e.Left) || ExprMayFail(e.Right)
	}
	return false
}

// HoldsCondition reports an expression that is, or holds below its operators,
// a comparison, an || or an &&: a node whose value an operator makes from one
// still holds no heap value (plan §12).
func HoldsCondition(expr ast.Expression) bool {
	return IsCondition(expr) || slices.ContainsFunc(operatorOperands(expr), HoldsCondition)
}

// IsCondition reports a comparison, an || or an &&.
func IsCondition(expr ast.Expression) bool {
	_, isOr := ast.IsLogicalOr(expr)
	_, isAnd := ast.IsLogicalAnd(expr)
	return isOr || isAnd || isComparison(expr)
}

// AndSides splits an && into its final side and the sides before it, which it
// tests; any other expression is its own final side, with none before it.
func AndSides(expr ast.Expression) (final ast.Expression, tested []ast.Expression) {
	if _, isAnd := ast.IsLogicalAnd(expr); !isAnd {
		return expr, nil
	}
	sides := ast.LogicalSides(expr, token.SYM_COND_AND)
	return sides[len(sides)-1], sides[:len(sides)-1]
}

// operatorOperands returns what expr applies its operator to, a range
// literal's bounds included, and nothing for any other expression.
func operatorOperands(expr ast.Expression) []ast.Expression {
	switch e := expr.(type) {
	case *ast.RangeLiteral:
		return ast.ExprChildren(e)
	case ast.Operation:
		return e.Operands()
	}
	return nil
}

// isSelection reports an expression that is a selection itself: a checked
// read, an || or a comparison.
func isSelection(expr ast.Expression) bool {
	_, isOr := ast.IsLogicalOr(expr)
	return isOr || IsRead(expr) || isComparison(expr)
}

// OwnerOf names the binding that owns the value expr reads: a name's own, an
// element or a row of a named array, a column of a named table, or a part of
// one of those. It reports false where no binding does, as in a call's result.
func OwnerOf(expr ast.Expression) (string, bool) {
	for {
		switch read := expr.(type) {
		case *ast.Identifier:
			return read.Value, true
		case *ast.ArrayRangeExpression:
			expr = read.Array
		case *ast.DotExpression:
			expr = read.Left
		default:
			return "", false
		}
	}
}

// IsRead reports a checked index read.
func IsRead(expr ast.Expression) bool {
	_, ok := expr.(*ast.ArrayRangeExpression)
	return ok
}

// SelectionsOf returns the selections node reads, in execution order: an
// eval's or a check's, and none for any other node.
func SelectionsOf(node Node) []SelectionRef {
	switch n := node.(type) {
	case *Eval:
		return n.Selections
	case *Check:
		return n.Selections
	}
	return nil
}

// TakenExpr returns the expression whose value reader takes ownership of as
// its own outcome, from the selection that is it: a check's bare left operand,
// in place, and nil for any other node. LastAndOperand walks an && chain, so
// callers find it once per reader, not once per selection.
func TakenExpr(reader Node) ast.Expression {
	ch, isCheck := reader.(*Check)
	if !isCheck {
		return nil
	}
	return ast.LastAndOperand(ch.Expr.Left)
}

// isComparison reports a comparison, whose operands are its own check's.
func isComparison(expr ast.Expression) bool {
	infix, isInfix := expr.(*ast.InfixExpression)
	return isInfix && infix.Token.IsComparison()
}

// MayFail reports a check that can fail to yield: every one, since its
// comparison may not hold.
func (ch *Check) MayFail() bool { return true }

// Supplier is a node whose value a mapping can take: an eval, or a check,
// whose value is its left operand.
type Supplier interface {
	Outcome
	// Source is the expression the node evaluates.
	Source() ast.Expression
	slots() []Slot
}

func (ev *Eval) Source() ast.Expression  { return ev.Expr }
func (ch *Check) Source() ast.Expression { return ch.Expr }

func (ev *Eval) slots() []Slot  { return ev.Slots }
func (ch *Check) slots() []Slot { return ch.Slots }

// Gate admits or rejects the statement for its whole region (plan §4, §9):
// Body runs where every slot of the outcome Cond names yielded, and no
// mapping commits where one did not. A gate binds no outcome, takes no value,
// and closes the region it sits in.
type Gate struct {
	Cond OutcomeID
	Body []Node
}

// Node is one operation of an assignment's execute region: an *Eval, a
// *First, a *Check, a *Last, an *Align, an *All or a *Gate.
type Node interface {
	node()
}

func (*Eval) node()  {}
func (*First) node() {}
func (*Check) node() {}
func (*Last) node()  {}
func (*Align) node() {}
func (*All) node()   {}
func (*Gate) node()  {}

// Outcome is a node whose outcome a mapping can take: an eval, a check, a
// first or a last. A gate is no outcome, and a first or a last nested as a
// side of the other binds none, though its value can still be taken.
// MayFail reports one a failure can keep from yielding, wherever it sits.
type Outcome interface {
	Node
	MayFail() bool
}

// result returns the outcome a node binds: none for a gate, or for a first or
// a last that is a side of the other and that no align or all names.
func result(node Node) (OutcomeID, bool) {
	switch n := node.(type) {
	case *Eval:
		return n.Result, true
	case *Check:
		return n.Result, true
	case *First:
		return n.Result, n.Result != NoOutcome
	case *Last:
		return n.Result, n.Result != NoOutcome
	case *Align:
		return n.Result, true
	case *All:
		return n.Result, true
	}
	return NoOutcome, false
}

// Outcomes counts the outcomes node binds, those of the nodes inside its
// sides included, so that the node after it takes the next ID in execution
// order. It is asked about a value, never about a gate, whose body holds the
// values and is counted through them.
func Outcomes(node Node) int {
	total := 0
	if _, binds := result(node); binds {
		total = 1
	}
	for _, side := range sidesOf(node) {
		for _, sideNode := range side {
			total += Outcomes(sideNode)
		}
	}
	return total
}

// SlotCount is the number of slots node's outcome has: one bit for an all,
// which has no value.
func SlotCount(node Node) int {
	switch n := node.(type) {
	case *Eval:
		return len(n.Slots)
	case *Check:
		return len(n.Slots)
	case *First:
		return len(n.Types)
	case *Last:
		return len(n.Types)
	case *Align:
		return len(n.Types)
	}
	return 1
}

// Suppliers returns the nodes a mapping can take node's value from, in the
// order they run: an eval or a check supplies its own, a first each side's,
// a last its final side's, and an align the node it repeats.
func Suppliers(node Node) []Supplier {
	sources := slotSources(node, 0)
	sups := make([]Supplier, len(sources))
	for i, src := range sources {
		sups[i] = src.node
	}
	return sups
}

// SideSuppliers returns the nodes a mapping can take a side's value from, in
// the order they run, as Suppliers gives a node's.
func SideSuppliers(side []Node) []Supplier {
	sources := sideSources(side, 0)
	sups := make([]Supplier, len(sources))
	for i, src := range sources {
		sups[i] = src.node
	}
	return sups
}

// slotSources returns the nodes that can supply slot i of node's value, in
// the order they run, each with the slot of its own it gives: slot i, or the
// one slot an align repeats.
func slotSources(node Node, i int) []source {
	switch n := node.(type) {
	case *First:
		var sources []source
		for _, side := range n.Sides {
			sources = append(sources, sideSources(side, i)...)
		}
		return sources
	case *Last:
		return sideSources(n.final(), i)
	}
	sup := node.(Supplier)
	id, _ := result(sup)
	return []source{{ref: OutcomeRef{Outcome: id, Slot: i}, node: sup}}
}

// sideSources returns the nodes that can supply slot i of a side's value, as
// slotSources gives a node's: through an align, each slot is its source's one.
func sideSources(side []Node, i int) []source {
	if _, isAlign := sideValue(side).(*Align); isAlign {
		return slotSources(side[len(side)-2], 0)
	}
	return slotSources(sideValue(side), i)
}

// leaves returns the evals and checks a node that is only tested runs whose
// outcomes are only tested, in the order they run: an eval or a check is its
// own, and a first or a last has those of each side, as appendRegionLeaves
// adds a region's.
func leaves(node Node) []Supplier {
	if sup, isSupplier := node.(Supplier); isSupplier {
		return []Supplier{sup}
	}

	var sups []Supplier
	for _, side := range sidesOf(node) {
		sups = appendRegionLeaves(sups, side, sourceIndex(side))
	}
	return sups
}

// appendRegionLeaves adds those evals and checks of a region that are only
// tested, whose node at source gives its value, or none where source is the
// region's length: every one of that node and those after it, and of each
// node before it, a selection, every one where its reader only tests it, and
// otherwise, whose value its reader reads, only those it tests itself.
func appendRegionLeaves(tested []Supplier, region []Node, source int) []Supplier {
	_, children, _, _ := regionChildren(region)
	only := testedSelections(region, children)
	for _, node := range region[:source] {
		if only[node] {
			tested = append(tested, leaves(node)...)
			continue
		}
		tested = appendTested(tested, node)
	}
	for _, node := range region[source:] {
		tested = append(tested, leaves(node)...)
	}
	return tested
}

// testedSelections returns the selections of region, whose selection tree is
// children, that their readers only test.
func testedSelections(region []Node, children [][]Node) map[Node]bool {
	only := make(map[Node]bool)
	for i, direct := range children {
		sels := SelectionsOf(region[i])
		for j, sel := range direct {
			if sels[j].Tested {
				only[sel] = true
			}
		}
	}
	return only
}

// sidesOf returns the sides of a first or a last, and none for any other node.
func sidesOf(node Node) [][]Node {
	switch n := node.(type) {
	case *First:
		return n.Sides
	case *Last:
		return n.Sides
	}
	return nil
}

// holds reports whether id names a node inside node: one of its sides' nodes,
// or a node inside one of those.
func holds(node Node, id OutcomeID) bool {
	for _, side := range sidesOf(node) {
		for _, sideNode := range side {
			if bound, binds := result(sideNode); binds && bound == id {
				return true
			}
			if holds(sideNode, id) {
				return true
			}
		}
	}
	return false
}

// NodeIndex holds a plan's nodes by the outcome each binds.
type NodeIndex map[OutcomeID]Node

// Index returns the plan's nodes that bind an outcome, those inside another's
// region included, by that outcome.
func (p *AssignPlan) Index() NodeIndex {
	index := make(NodeIndex)
	index.add(p.Execute)
	return index
}

// add adds each of nodes that binds an outcome, and each such node inside one
// of them.
func (index NodeIndex) add(nodes []Node) {
	for _, node := range nodes {
		if bound, binds := result(node); binds {
			index[bound] = node
		}
		for _, nested := range nestedRegions(node) {
			index.add(nested)
		}
	}
}

// nestedRegions returns the regions inside node: a gate's body, or a first's
// or a last's sides.
func nestedRegions(node Node) [][]Node {
	if gate, isGate := node.(*Gate); isGate {
		return [][]Node{gate.Body}
	}
	return sidesOf(node)
}

// outcomeSlotType is the type of slot i of the outcome node binds; inRange is
// false where node binds no such slot, as an all, which has no value, binds
// none.
func outcomeSlotType(node Node, i int) (t Type, inRange bool) {
	var types []Type
	switch n := node.(type) {
	case *Eval:
		types = slotTypes(n.Slots)
	case *Check:
		types = slotTypes(n.Slots)
	case *First:
		types = n.Types
	case *Last:
		types = n.Types
	case *Align:
		types = n.Types
	}
	if i < 0 || i >= len(types) {
		return nil, false
	}
	return types[i], true
}

// slotTypes lists the type of each slot.
func slotTypes(slots []Slot) []Type {
	types := make([]Type, len(slots))
	for i, slot := range slots {
		types[i] = slot.Type
	}
	return types
}

type TargetKind int

const (
	// LocalTarget is an ordinary local binding.
	LocalTarget TargetKind = iota
	// DiscardTarget is a `_` slot: an independent sink, never bound or named.
	DiscardTarget
	// OutputTarget is a function output binding. It is bound at function
	// entry, so it is never fresh, and a commit writes only the output.
	OutputTarget
)

// Target is one LHS location; a discard has no name and no type. Type is the
// binding's merged target type. TypeOwnsHeap: that type requires heap
// cleanup. HoldsHeap: the previously stored value carries a heap-ownership
// obligation a replacement must take or release. The two differ when a
// transfer widened a static-typed binding, so both are recorded. Fresh: no
// previous value; HoldsHeap is then false, but the reverse is not inferred.
type Target struct {
	Kind TargetKind
	Name string
	Type Type

	TypeOwnsHeap bool
	Fresh        bool
	HoldsHeap    bool
}

// binds reports a named binding, local or output; both take a transfer and
// replace the value they hold under the same rules.
func (t Target) binds() bool {
	return t.Kind == LocalTarget || t.Kind == OutputTarget
}

type OutcomeRef struct {
	Outcome OutcomeID
	Slot    int
}

// Transfer is how a commit mapping hands its outcome to its target (plan
// §6, §8); Elaborate derives it. A print invocation takes an owned slot as a
// Move, which is always the case and so is not recorded.
type Transfer int

const (
	Store Transfer = iota // unmanaged value into a non-owning target
	Move                  // owned outcome handed to the target; for a borrowed outcome, the target takes the owner's old value (the owner is replaced in the same group)
	Copy                  // the target gets its own owned copy: of a borrowed outcome, or of an unmanaged value entering a TypeOwnsHeap target
)

// SkipPolicy is what a binding holds where its mapping did not commit: its
// outcome skipped, or a gate rejected the statement (plan §9).
type SkipPolicy int

const (
	NoSkipPolicy SkipPolicy = iota // the mapping always commits, or the target is a discard, which keeps nothing
	KeepOnSkip                     // the binding keeps the value it holds
	ZeroOnSkip                     // a fresh binding holds its type's zero
)

// Mapping is one recorded target = outcome commit pair; the lowerer
// consumes it as recorded, never rematching by name or position. It commits
// where its outcome yielded, under a gate only where the gate admitted, and
// follows OnSkip elsewhere. Transfers holds one entry per node that can
// supply the value, as Suppliers lists them: the outcome's own eval or check,
// each side of a first in order, or a last's final side.
type Mapping struct {
	Target    Target
	Outcome   OutcomeRef
	Transfers []Transfer
	OnSkip    SkipPolicy
}

// Releases are what a plan frees, derived by Elaborate (plan §8, §12). Inline
// drops (Read, Exit, Tested, Skipped, Unneeded) run where their values die on
// each path; commit-decided drops (Discarded, Replaced) run in the release
// block after commit.
type Releases struct {
	Read      []OutcomeRef // an owned selection its reader only reads, released right after the reader runs
	Exit      []OutcomeRef // an owned selection a later selection of its reader may fail beside, released on each such failure's exit
	Tested    []OutcomeRef // an owned outcome nothing takes, which an eval or a check that is only tested built, released once it ran
	Skipped   []OutcomeRef // what a check built before it failed, which its binding never took, released only where it failed
	Unneeded  []OutcomeRef // a slot an eval or a check built with its others, which its context did not need, released where the node ran and the slot did not
	Discarded []OutcomeRef // an owned outcome mapped to `_`, released after commit where its eval or check built it
	Replaced  []string     // a binding whose old value is released after every mapping, where the mapping that replaces it committed
}

// ReleaseIndex holds a plan's releases as its lowering and expanded print look
// them up: the Read and Exit drops as sets, and the slots of the other inline
// drops and of the discards by outcome, in the order Releases lists them.
// Releases stay the plan's one form, from which each consumer derives this.
type ReleaseIndex struct {
	Read      map[OutcomeRef]bool
	Exit      map[OutcomeRef]bool
	Tested    map[OutcomeID][]int
	Skipped   map[OutcomeID][]int
	Unneeded  map[OutcomeID][]int
	Discarded map[OutcomeID][]int
}

// ReleaseIndex returns p's releases indexed by outcome, a nil map for each
// empty list.
func (p *AssignPlan) ReleaseIndex() ReleaseIndex {
	return ReleaseIndex{
		Read:      outcomeRefSet(p.Read),
		Exit:      outcomeRefSet(p.Exit),
		Tested:    slotsByOutcome(p.Tested),
		Skipped:   slotsByOutcome(p.Skipped),
		Unneeded:  slotsByOutcome(p.Unneeded),
		Discarded: slotsByOutcome(p.Discarded),
	}
}

// outcomeRefSet returns refs as a set, nil when there are none.
func outcomeRefSet(refs []OutcomeRef) map[OutcomeRef]bool {
	if len(refs) == 0 {
		return nil
	}
	set := make(map[OutcomeRef]bool, len(refs))
	for _, ref := range refs {
		set[ref] = true
	}
	return set
}

// slotsByOutcome returns the slots refs names by outcome, each outcome's in
// the order refs lists them, nil when there are none.
func slotsByOutcome(refs []OutcomeRef) map[OutcomeID][]int {
	if len(refs) == 0 {
		return nil
	}
	slots := make(map[OutcomeID][]int, len(refs))
	for _, ref := range refs {
		slots[ref.Outcome] = append(slots[ref.Outcome], ref.Slot)
	}
	return slots
}

// Head is what every plan carries.
type Head struct {
	Label  string // the header: the plan's kind, then an assignment's targets, e.g. "assign a, b" or "print"; not unique, never referenced
	Func   string // display signature of the owning function specialization; empty at the script root
	Source string // source rendering of the statement
}

// Heading returns the head; both plan kinds embed Head, so it gives a Plan's
// head whatever its kind.
func (h Head) Heading() Head { return h }

// Plan is one statement's plan: an *AssignPlan or a *PrintPlan.
type Plan interface {
	Heading() Head
	Render(expanded bool) string
}

// AssignPlan is the execution plan for one assignment statement; prepare and
// finish phases are absent until carries and collectors land. Execute holds
// the execute region's nodes in execution order: the values the commit maps,
// or a gate's condition and then the gate, whose region holds them. An eval or
// a check among them, a value or the condition, follows its selections.
type AssignPlan struct {
	Head
	Execute []Node
	Commit  []Mapping
	Releases
}

// Gate returns the gate that closes the execute region, nil for a statement
// without one.
func (p *AssignPlan) Gate() *Gate {
	gate, _ := p.Execute[len(p.Execute)-1].(*Gate)
	return gate
}

// Condition returns the node whose outcome a gate takes, the one just before
// it: a check or an eval, after its selections, a last or a first. It is nil
// for a statement without a gate.
func (p *AssignPlan) Condition() Node {
	if p.Gate() == nil {
		return nil
	}
	return p.Execute[len(p.Execute)-2]
}

// tests returns the evals and checks whose outcomes are only tested, in the
// order they run: those of a gate's condition, then those of each value that
// no mapping takes from, and, of each selection, those its reader does not
// read.
func (p *AssignPlan) tests() []Supplier {
	var tested []Supplier
	if p.Gate() != nil {
		cond := p.Execute[:len(p.Execute)-1]
		tested = appendRegionLeaves(tested, cond, len(cond)-1)
	}

	values := p.valueRegion()
	return appendRegionLeaves(tested, values, len(values))
}

// appendTested adds the evals and checks of node that are only tested: those
// of every side before the final one of a last, wherever the last sits, and
// those a side's region tests.
func appendTested(tested []Supplier, node Node) []Supplier {
	switch n := node.(type) {
	case *Last:
		for _, side := range n.Sides[:len(n.Sides)-1] {
			tested = appendRegionLeaves(tested, side, sourceIndex(side))
		}
		return appendTestedSide(tested, n.final())
	case *First:
		for _, side := range n.Sides {
			tested = appendTestedSide(tested, side)
		}
	}
	return tested
}

// appendTestedSide adds the evals and checks of a side whose value is taken
// that are only tested, as appendRegionLeaves adds a region's that gives
// no value of its own: of the node an align repeats, which passes its value
// on, and of each selection.
func appendTestedSide(tested []Supplier, side []Node) []Supplier {
	return appendRegionLeaves(tested, side, len(side))
}

// Values returns the nodes whose outcomes the commit maps: those of the value
// region that are no selections.
func (p *AssignPlan) Values() []Node {
	var values []Node
	for _, node := range p.valueRegion() {
		values = values[:len(values)-selectionCount(node)]
		values = append(values, node)
	}
	return values
}

// valueRegion returns the region that holds the values the commit maps: a
// gate's, or the whole execute region of a statement without a gate.
func (p *AssignPlan) valueRegion() []Node {
	if gate := p.Gate(); gate != nil {
		return gate.Body
	}
	return p.Execute
}

// selectionCount is how many direct selections precede node in its region's
// post-order stack: an eval's or a check's, and none for any other node.
func selectionCount(node Node) int {
	return len(SelectionsOf(node))
}

// regionChildren resolves the post-order selection tree of region: it returns
// where in region the top-level roots remaining on the stack sit, and each
// position's direct selection nodes in execution order. When any node claims
// more selections than precede it on the stack, bad is that node, avail is the
// stack depth, and neither it nor any node after it is given its selections.
func regionChildren(region []Node) (roots []int, children [][]Node, bad Node, avail int) {
	children = make([][]Node, len(region))
	for i, node := range region {
		k := selectionCount(node)
		if k > len(roots) {
			return nil, children, node, len(roots)
		}
		children[i] = make([]Node, k)
		for j, at := range roots[len(roots)-k:] {
			children[i][j] = region[at]
		}
		roots = append(roots[:len(roots)-k], i)
	}
	return roots, children, nil, 0
}

// selectionReleases derives the Read and Exit drops for owned selections across
// every region of the plan, in deterministic execution order.
func (p *AssignPlan) selectionReleases() (read, exit []OutcomeRef) {
	appendRegionSelectionDrops(p.Execute, &read, &exit)
	return read, exit
}

// appendRegionSelectionDrops records the drops of the owned selections of
// region's nodes, each node's after those of the regions nested in it.
func appendRegionSelectionDrops(region []Node, read, exit *[]OutcomeRef) {
	_, children, _, _ := regionChildren(region)
	for i, node := range region {
		for _, nested := range nestedRegions(node) {
			appendRegionSelectionDrops(nested, read, exit)
		}
		appendReaderDrops(node, children[i], read, exit)
	}
}

// appendReaderDrops records a Read drop for each owned slot of reader's direct
// selections that reader reads and does not take, and an Exit drop for each
// one that a later selection of reader may fail beside, keeping reader from
// running. One reader only tests is released where it ran, as Tested lists
// it. A selection's own MayFail covers its subtree, as a node can fail where
// one it reads can.
func appendReaderDrops(reader Node, direct []Node, read, exit *[]OutcomeRef) {
	sels := SelectionsOf(reader)
	takenExpr := TakenExpr(reader)
	lastFailing := lastMayFail(direct)
	for j, sel := range direct {
		if sels[j].Tested {
			continue
		}
		owned := ownedSlots(sel)
		if sels[j].Expr != takenExpr {
			*read = append(*read, owned...)
		}
		if j < lastFailing {
			*exit = append(*exit, owned...)
		}
	}
}

// lastMayFail returns the index of the last of nodes that may fail to yield,
// or -1 when none may.
func lastMayFail(nodes []Node) int {
	for j := len(nodes) - 1; j >= 0; j-- {
		if out, isOutcome := nodes[j].(Outcome); isOutcome && out.MayFail() {
			return j
		}
	}
	return -1
}

// ownedSlots returns the owned slots of a selection its reader reads: an
// eval's, since a first or a check a reader reads holds no heap value.
func ownedSlots(sel Node) []OutcomeRef {
	ev, isEval := sel.(*Eval)
	if !isEval {
		return nil
	}
	var refs []OutcomeRef
	for s, slot := range ev.Slots {
		if slot.Ownership == Owned {
			refs = append(refs, OutcomeRef{Outcome: ev.Result, Slot: s})
		}
	}
	return refs
}

// selectionSite is where a selection sits in its region's selection tree:
// the node that reads it, and the exit drops a failure at or under it runs
// for that reader, of the reader's earlier owned selections, in the order the
// lowering frees them, the one the reader takes first, then the rest newest
// first.
type selectionSite struct {
	reader Node
	exits  []OutcomeRef
}

// selectionSites maps each selection of region, whose selection tree is
// children, to its site, whose exits are the ones exitSet, a plan's Exit
// drops, holds.
func selectionSites(region []Node, children [][]Node, exitSet map[OutcomeRef]bool) map[Node]selectionSite {
	sites := make(map[Node]selectionSite)
	for i, direct := range children {
		reader := region[i]
		sels := SelectionsOf(reader)
		takenExpr := TakenExpr(reader)
		var taken, exits []OutcomeRef
		var rest [][]OutcomeRef
		for j, sel := range direct {
			sites[sel] = selectionSite{reader: reader, exits: exits}
			var owned []OutcomeRef
			for _, ref := range ownedSlots(sel) {
				if exitSet[ref] {
					owned = append(owned, ref)
				}
			}
			if len(owned) == 0 {
				continue
			}
			if sels[j].Expr == takenExpr {
				taken = append(taken, owned...)
			} else {
				rest = append(rest, owned)
			}
			exits = slices.Clone(taken)
			for k := len(rest) - 1; k >= 0; k-- {
				exits = append(exits, rest[k]...)
			}
		}
	}
	return sites
}

// source is one node a mapping can take its value from, and the slot it
// gives.
type source struct {
	ref  OutcomeRef
	node Supplier
}

func (s source) slot() Slot { return s.node.slots()[s.ref.Slot] }

// value returns the node among the values that binds outcome id, nil when
// none does. It walks the value region back from its end, passing over each
// node's post-order selection subtree, so a lookup for each mapping allocates
// nothing.
func (p *AssignPlan) value(id OutcomeID) Node {
	region := p.valueRegion()
	skip := 0
	for i := len(region) - 1; i >= 0; i-- {
		node := region[i]
		if skip > 0 {
			skip += selectionCount(node) - 1
			continue
		}
		if bound, binds := result(node); binds && bound == id {
			return node
		}
		skip = selectionCount(node)
	}
	return nil
}

// sources returns the nodes that can supply ref's value, in the order they
// run, each with the slot it gives: the outcome's own eval or check, or the
// suppliers of a first or a last. It is empty when ref names no value.
func (p *AssignPlan) sources(ref OutcomeRef) []source {
	node := p.value(ref.Outcome)
	if node == nil {
		return nil
	}
	return slotSources(node, ref.Slot)
}

// BuildsTogether reports a supplier whose slots come from no operator, a call
// that builds them all at once, so it runs whole whatever its context needs:
// an eval's expression, or a check's left operand, in place. An operator
// combines each slot on its own.
func BuildsTogether(sup Supplier) bool {
	expr := ast.Expression(nil)
	switch n := sup.(type) {
	case *Eval:
		expr = n.Expr
	case *Check:
		expr = ast.LastAndOperand(n.Expr.Left)
	}
	_, isOperation := expr.(ast.Operation)
	return !isOperation
}

// partialNeeds returns the suppliers among the values that can run where only
// some of their slots are needed (plan §4): those in a side after one whose
// slots yield apart, or below a selection whose own need can be partial. A
// node of one slot is needed whenever it runs, and a side after ones that
// yield as a whole runs with every slot needed or not at all.
func (p *AssignPlan) partialNeeds() map[Supplier]bool {
	found := make(map[Supplier]bool)
	index := p.Index()
	for _, node := range p.Values() {
		index.markPartialNeeds(found, node, false)
	}
	return found
}

// markPartialNeeds adds the suppliers of node that can run under a partial
// need to found; partial says node's own need can be.
func (index NodeIndex) markPartialNeeds(found map[Supplier]bool, node Node, partial bool) {
	if SlotCount(node) == 1 {
		partial = false
	}
	if sup, isSupplier := node.(Supplier); isSupplier {
		if partial {
			found[sup] = true
		}
		return
	}

	apart := false
	for _, side := range sidesOf(node) {
		for _, sideNode := range side {
			index.markPartialNeeds(found, sideNode, partial || apart)
		}
		apart = apart || index.YieldsApart(sideValue(side))
	}
}

// YieldsApart reports a node whose slots can yield apart: a check of several
// slots, an eval that reads a selection that can fail and whose slots can, or
// a first or a last one of whose sides can. An align's or an all's yield as
// their one source's do.
func (index NodeIndex) YieldsApart(node Node) bool {
	switch n := node.(type) {
	case *Check:
		return len(n.Slots) > 1
	case *Eval:
		for _, sel := range n.Selections {
			// ExprMayFail comes last, since it walks the whole expression.
			if index.YieldsApart(index[sel.Outcome]) && ExprMayFail(sel.Expr) {
				return true
			}
		}
	case *First, *Last:
		for _, side := range sidesOf(n) {
			if index.YieldsApart(sideValue(side)) {
				return true
			}
		}
	}
	return false
}

// unneeded reports a source a binding takes whose slot its node can build
// where the slot was not needed: an owned slot of a node that builds its
// slots together under a need that can be partial (plan §8).
func unneeded(src source, partial map[Supplier]bool) bool {
	return src.slot().Ownership == Owned && BuildsTogether(src.node) && partial[src.node]
}

// maySkip reports a mapping whose own outcome may skip. A mapping takes the
// outcome of a value, which no fallback follows, so the outcome skips wherever
// the node that binds it fails: a first through its last side, and a last
// always, a side before its final one being able to fail. A gate's rejection is no skip of one
// mapping: it leaves every mapping of the statement unapplied together.
func (p *AssignPlan) maySkip(m Mapping) bool {
	return p.value(m.Outcome.Outcome).(Outcome).MayFail()
}

// mayNotCommit reports a mapping that some path leaves unapplied, so that its
// binding needs a skip policy: its outcome may skip, or a gate may reject the
// statement.
func (p *AssignPlan) mayNotCommit(m Mapping) bool {
	return p.Gate() != nil || p.maySkip(m)
}

// PrintArg is one argument of a print invocation: a string literal, or an
// outcome whose every slot is printed in order. The invocation formats a
// literal in place, reading the bindings its markers name, and never builds
// the interpolated string, so a literal has no eval and no outcome to
// release. Outcome is unused beside a Literal.
type PrintArg struct {
	Literal *ast.StringLiteral
	Outcome OutcomeID
}

// PrintPlan is the execution plan for one print statement (plan §3): its
// evals, then one invocation that prints every argument on one line. It has
// no commit. The invocation takes each owned slot it is handed and releases
// it, and reads any other slot where it lies.
type PrintPlan struct {
	Head
	Evals []*Eval
	Args  []PrintArg
}
