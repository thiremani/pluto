package pir

import (
	"fmt"
	"slices"

	"github.com/thiremani/pluto/ast"
)

// Validate runs on every elaborated plan before lowering (plan §14). Several
// invariants have no natural panic site — an unmapped outcome silently never
// commits, a missing release leaks — so a failure is an ICE. compatible is
// the compiler's directional binding-compatibility relation (target,
// outcome), never display or mangle equality.
func Validate(p *AssignPlan, compatible func(target, outcome Type) bool) error {
	if err := validateHead(p.Head); err != nil {
		return err
	}
	if len(p.Execute) == 0 {
		return fmt.Errorf("plan %s has no evals", p.Label)
	}

	next, err := p.validateGate(compatible)
	if err != nil {
		return err
	}

	slots, err := p.validateValues(next, compatible)
	if err != nil {
		return err
	}

	if err := p.validateTested(); err != nil {
		return err
	}

	if len(p.Commit) != slots {
		return fmt.Errorf("plan %s: commit has %d mappings for %d outcome slots", p.Label, len(p.Commit), slots)
	}

	outcomes, err := p.validateOutcomes()
	if err != nil {
		return err
	}

	replaced := make(map[string]bool, slots)
	for i, m := range p.Commit {
		if err := p.validateMapping(m, outcomes[i], compatible); err != nil {
			return err
		}
		if m.Target.binds() && m.Target.HoldsHeap {
			replaced[m.Target.Name] = true
		}
	}

	return p.validateReleases(replaced)
}

// validateValues checks the region whose values the commit maps, its nodes
// starting at next: each value, and the post-order selection subtrees before
// it. It returns how many slots the values have.
func (p *AssignPlan) validateValues(next int, compatible func(target, outcome Type) bool) (int, error) {
	region := p.valueRegion()
	roots, children, err := validateRegionTree(p.Label, region)
	if err != nil {
		return 0, err
	}
	isRoot := make(map[Node]bool, len(roots))
	for _, root := range roots {
		isRoot[root] = true
	}

	slots := 0
	for _, node := range region {
		if !isRoot[node] {
			if err := validateSelectionNode(p.Label, next, node, children[node], compatible); err != nil {
				return 0, err
			}
			next += Outcomes(node)
			continue
		}

		switch n := node.(type) {
		case *Eval:
			if err := validateEval(p.Label, next, n, children[n]); err != nil {
				return 0, err
			}
		case *Check:
			if err := validateCheck(p.Label, next, n, children[n], compatible); err != nil {
				return 0, err
			}
		case *First:
			if err := validateFirst(p.Label, next, n, compatible); err != nil {
				return 0, err
			}
		case *Last:
			if err := validateDense(p.Label, "last", n.Result, next); err != nil {
				return 0, err
			}
			if err := validateLast(p.Label, fmt.Sprintf("last %%t%d", next), next+1, n, false, compatible); err != nil {
				return 0, err
			}
		default:
			return 0, fmt.Errorf("plan %s: unknown execute node %T", p.Label, node)
		}
		if err := validateUse(p.Label, fmt.Sprintf("%s %%t%d", word(node), next), "the commit", node, false); err != nil {
			return 0, err
		}
		slots += SlotCount(node)
		next += Outcomes(node)
	}
	return slots, nil
}

// validateGate checks what a gated plan's execute region holds beside its
// values: one condition — a check or eval after its selections, a last, or a
// first, which can fail, or the gate would never reject (validateTested holds
// an eval to that) — then the gate that takes it and admits a region. It
// returns the outcome ID the values start at. A gate anywhere else is no
// value, and the values' own validation rejects it.
func (p *AssignPlan) validateGate(compatible func(target, outcome Type) bool) (int, error) {
	gate := p.Gate()
	if gate == nil {
		return 0, nil
	}

	before := p.Execute[:len(p.Execute)-1]
	if len(before) == 0 {
		return 0, fmt.Errorf("plan %s: gate follows 0 nodes and takes one condition", p.Label)
	}
	roots, children, err := validateRegionTree(p.Label, before)
	if err != nil {
		return 0, err
	}
	if len(roots) != 1 {
		return 0, fmt.Errorf("plan %s: gate follows %d nodes and takes one condition", p.Label, len(roots))
	}
	cond := roots[0]
	id, err := validateSelectionNodes(p.Label, 0, before[:len(before)-1], children, compatible)
	if err != nil {
		return 0, err
	}

	switch c := cond.(type) {
	case *Check:
		if err := validateCheck(p.Label, id, c, children[c], compatible); err != nil {
			return 0, err
		}
	case *Eval:
		if err := validateEval(p.Label, id, c, children[c]); err != nil {
			return 0, err
		}
	case *Last:
		if err := validateDense(p.Label, "last", c.Result, id); err != nil {
			return 0, err
		}
		if err := validateLast(p.Label, fmt.Sprintf("last %%t%d", id), id+1, c, true, compatible); err != nil {
			return 0, err
		}
	case *First:
		if err := validateFirst(p.Label, id, c, compatible); err != nil {
			return 0, err
		}
		if !c.MayFail() {
			return 0, fmt.Errorf("plan %s: first %%t%d cannot fail, so the gate that takes it would never reject", p.Label, id)
		}
	default:
		return 0, fmt.Errorf("plan %s: gate follows %T, which is no condition", p.Label, cond)
	}
	if err := validateUse(p.Label, fmt.Sprintf("%s %%t%d", word(cond), id), "the gate", cond, true); err != nil {
		return 0, err
	}

	if bound, _ := result(cond); gate.Cond != bound {
		return 0, fmt.Errorf("plan %s: gate takes %%t%d where its condition binds %%t%d", p.Label, gate.Cond, bound)
	}
	if len(gate.Body) == 0 {
		return 0, fmt.Errorf("plan %s: gate admits an empty region", p.Label)
	}
	return id + Outcomes(cond), nil
}

// validateRegionTree checks that every node in region has enough preceding
// nodes on the post-order stack for its direct selections and that each direct
// child has an allowed kind and binds the named outcome, returning the
// top-level roots and direct-selection map.
func validateRegionTree(plan string, region []Node) ([]Node, map[Node][]Node, error) {
	roots, children, bad, avail := regionChildren(region)
	if bad != nil {
		id, _ := result(bad)
		return nil, nil, fmt.Errorf("plan %s: %s %%t%d has %d selections, and %d nodes precede it", plan, word(bad), id, selectionCount(bad), avail)
	}
	for _, node := range region {
		direct := children[node]
		if len(direct) == 0 {
			continue
		}
		if err := validateSelectionBindings(plan, node, SelectionsOf(node), direct); err != nil {
			return nil, nil, err
		}
	}
	return roots, children, nil
}

// validateSelectionNodes checks each selection node in nodes starting at id,
// passing its own direct selection children when nested, and returns the next
// outcome ID.
func validateSelectionNodes(plan string, id int, nodes []Node, children map[Node][]Node, compatible func(target, outcome Type) bool) (int, error) {
	for _, node := range nodes {
		if err := validateSelectionNode(plan, id, node, children[node], compatible); err != nil {
			return 0, err
		}
		id += Outcomes(node)
	}
	return id, nil
}

// validateSelectionBindings checks that each direct child in direct matches
// the allowed node kinds and binds the Outcome named by its SelectionRef: a
// checked eval, and for a check also a first or a check.
func validateSelectionBindings(plan string, owner Node, sels []SelectionRef, direct []Node) error {
	ownerID, _ := result(owner)
	_, ofCheck := owner.(*Check)
	for j, sel := range sels {
		node := direct[j]
		allowed := false
		switch n := node.(type) {
		case *First, *Check:
			allowed = ofCheck
		case *Eval:
			allowed = n.Checked
		}
		if !allowed {
			want := "checked eval"
			if ofCheck {
				want = "first, check, or checked eval"
			}
			return fmt.Errorf("plan %s: %s %%t%d names %%t%d, and the node in its place is %T, no %s", plan, word(owner), ownerID, sel.Outcome, node, want)
		}
		if bound, binds := result(node); !binds || bound != sel.Outcome {
			return fmt.Errorf("plan %s: %s %%t%d names %%t%d, and the %s in its place binds %s", plan, word(owner), ownerID, sel.Outcome, word(node), outcomeName(bound, binds))
		}
	}
	return nil
}

// outcomeName spells the outcome a node binds, or that it binds none.
func outcomeName(id OutcomeID, binds bool) string {
	if !binds {
		return "no outcome"
	}
	return fmt.Sprintf("%%t%d", id)
}

// validateSelectionNode checks a node in selection position whose outcome is
// id, with direct, its own direct selection nodes: a first, a check or an
// eval, whose reader checks what it reads of it.
func validateSelectionNode(plan string, id int, node Node, direct []Node, compatible func(target, outcome Type) bool) error {
	switch n := node.(type) {
	case *First:
		return validateFirst(plan, id, n, compatible)
	case *Check:
		return validateCheck(plan, id, n, direct, compatible)
	case *Eval:
		return validateEval(plan, id, n, direct)
	default:
		return fmt.Errorf("plan %s: %T in selection position is no first, check, or eval", plan, node)
	}
}

// validateSelectionUnmanaged rejects a first or a check that a check reads as
// its selection and that supplies heap slots, since Step 2a leaves general
// heap-valued selections other than checked reads for Step 2b.
func validateSelectionUnmanaged(plan string, id int, node Node) error {
	for _, src := range slotSources(node, 0) {
		for s, slot := range src.node.slots() {
			if slot.Ownership != Unmanaged {
				return fmt.Errorf("plan %s: %s %%t%d, a check's selection, takes %%t%d slot %d, which is not unmanaged, and a check releases nothing it reads", plan, word(node), id, src.ref.Outcome, s)
			}
		}
	}
	return nil
}

// validateTested checks that every eval the plan only tests can fail: only
// whether it yields is read, so one that always yields decides nothing. A
// check can always fail, and a first or a last fails through what it holds.
func (p *AssignPlan) validateTested() error {
	for _, sup := range p.tests() {
		if ev, isEval := sup.(*Eval); isEval && !ev.MayFail() {
			return fmt.Errorf("plan %s: eval %%t%d is only tested and cannot fail, so it decides nothing", p.Label, ev.Result)
		}
	}
	return nil
}

// validateCheck checks a check whose outcome is id, with direct, its direct
// selection nodes: well-formed slots, at least one, what it reads of those
// nodes, and no un-split checked accesses outside them.
func validateCheck(plan string, id int, ch *Check, direct []Node, compatible func(target, outcome Type) bool) error {
	if err := validateDense(plan, "check", ch.Result, id); err != nil {
		return err
	}
	if len(ch.Slots) == 0 {
		return fmt.Errorf("plan %s: check %%t%d has no slots", plan, id)
	}

	node := fmt.Sprintf("check %%t%d", id)
	if err := validateSlots(plan, node, ch.Slots); err != nil {
		return err
	}
	if err := validateCheckSelectionRefs(plan, ch, direct, compatible); err != nil {
		return err
	}
	selections := make(map[ast.Expression]bool, len(ch.Selections))
	for _, sel := range ch.Selections {
		selections[sel.Expr] = true
	}
	return validateNoAccesses(plan, node, ch.Expr, selections)
}

// validateCheckSelectionRefs checks what a check reads of direct, its direct
// selection nodes: the selections CheckSelections lists, failing ones first
// in source order, then non-failing ||s in source order, each of its node's
// kind with one slot or the check's own. A check whose operands hold an || or
// an && below their operators holds only unmanaged slots until Step 2b, while
// checked-eval selections may feed heap-valued checks.
func validateCheckSelectionRefs(plan string, ch *Check, direct []Node, compatible func(target, outcome Type) bool) error {
	held := CheckSelections(ch.Expr)
	if len(held) != len(ch.Selections) {
		return fmt.Errorf("plan %s: check %%t%d has %d selections, and its operands hold %d selections below their operators", plan, ch.Result, len(ch.Selections), len(held))
	}

	heldByExpr := make(map[ast.Expression]SelectionRef, len(held))
	for _, sel := range held {
		heldByExpr[sel.Expr] = sel
	}

	takenExpr := TakenExpr(ch)
	nodeByExpr := make(map[ast.Expression]Node, len(ch.Selections))
	for j, sel := range ch.Selections {
		node := direct[j]
		want, isHeld := heldByExpr[sel.Expr]
		if !isHeld {
			return fmt.Errorf("plan %s: check %%t%d names %%t%d for %s, which its operands do not hold below their operators", plan, ch.Result, sel.Outcome, sel.Expr)
		}
		if _, dup := nodeByExpr[sel.Expr]; dup {
			return fmt.Errorf("plan %s: check %%t%d names %s twice", plan, ch.Result, sel.Expr)
		}
		nodeByExpr[sel.Expr] = node

		if err := validateSelectionTested(plan, ch, sel, want.Tested); err != nil {
			return err
		}
		if err := validateCheckSelectionKind(plan, ch, sel, node, sel.Expr == takenExpr, compatible); err != nil {
			return err
		}
		if count := SlotCount(node); count != 1 && count != len(ch.Slots) {
			return fmt.Errorf("plan %s: check %%t%d names %%t%d of %d slots, and has %d", plan, ch.Result, sel.Outcome, count, len(ch.Slots))
		}
	}

	var wantOrder []ast.Expression
	for _, sel := range held {
		if nodeByExpr[sel.Expr].(Outcome).MayFail() {
			wantOrder = append(wantOrder, sel.Expr)
		}
	}
	for _, sel := range held {
		if !nodeByExpr[sel.Expr].(Outcome).MayFail() {
			wantOrder = append(wantOrder, sel.Expr)
		}
	}
	for j, sel := range ch.Selections {
		if sel.Expr != wantOrder[j] {
			return fmt.Errorf("plan %s: check %%t%d names %%t%d for %s, where failing-first order requires %s", plan, ch.Result, sel.Outcome, sel.Expr, wantOrder[j])
		}
	}

	if CheckHoldsLogical(ch.Expr) {
		for s, slot := range ch.Slots {
			if slot.Ownership != Unmanaged {
				return fmt.Errorf("plan %s: check %%t%d holds an || or an && and its slot %d is not unmanaged", plan, ch.Result, s)
			}
		}
	}
	return nil
}

// validateCheckSelectionKind checks node, the one ch names for its selection
// sel: it is of the kind sel plans as, a first for an ||, a check for a
// comparison and an eval otherwise, and an eval or a check evaluates sel
// itself. A checked read fills ch's slots where ch takes it (takes), a first
// has a value exactly where ch reads it, and a first or a check that ch reads
// supplies only unmanaged slots.
func validateCheckSelectionKind(plan string, ch *Check, sel SelectionRef, node Node, takes bool, compatible func(target, outcome Type) bool) error {
	want := "eval"
	_, isOr := ast.IsLogicalOr(sel.Expr)
	switch {
	case isOr:
		want = "first"
	case isComparison(sel.Expr):
		want = "check"
	}
	if word(node) != want {
		return fmt.Errorf("plan %s: check %%t%d names %s %%t%d for %s", plan, ch.Result, word(node), sel.Outcome, sel.Expr)
	}

	var bound ast.Expression
	switch n := node.(type) {
	case *Eval:
		bound = n.Expr
	case *Check:
		bound = n.Expr
	}
	if bound != nil && bound != sel.Expr {
		return fmt.Errorf("plan %s: check %%t%d binds %%t%d to %s, where %s %%t%d evaluates %s", plan, ch.Result, sel.Outcome, sel.Expr, word(node), sel.Outcome, bound)
	}

	if ev, isEval := node.(*Eval); isEval {
		if ev.Checked && takes {
			return validateTakenRead(plan, ch, ev, compatible)
		}
		return nil
	}
	if err := validateUse(plan, fmt.Sprintf("%s %%t%d", word(node), sel.Outcome), fmt.Sprintf("check %%t%d", ch.Result), node, sel.Tested); err != nil {
		return err
	}
	if sel.Tested {
		return nil
	}
	return validateSelectionUnmanaged(plan, int(sel.Outcome), node)
}

// validateSelectionTested checks that sel says owner only tests it exactly where
// tested, as owner's operands hold sel, says so.
func validateSelectionTested(plan string, owner Node, sel SelectionRef, tested bool) error {
	if sel.Tested == tested {
		return nil
	}
	ownerID, _ := result(owner)
	if tested {
		return fmt.Errorf("plan %s: %s %%t%d only tests %%t%d, %s, which does not say so", plan, word(owner), ownerID, sel.Outcome, sel.Expr)
	}
	return fmt.Errorf("plan %s: %s %%t%d says it only tests %%t%d, %s, no side before an &&'s final one", plan, word(owner), ownerID, sel.Outcome, sel.Expr)
}

// validateTakenRead checks the slots of ch, a check that takes ev, its bare
// left operand: an owned read fills one slot, and every slot has the read's
// ownership and a type the read's fits.
func validateTakenRead(plan string, ch *Check, ev *Eval, compatible func(target, outcome Type) bool) error {
	read := ev.Slots[0]
	if read.Ownership == Owned && len(ch.Slots) > 1 {
		return fmt.Errorf("plan %s: check %%t%d repeats owned selection %%t%d across %d slots", plan, ch.Result, ev.Result, len(ch.Slots))
	}
	for s, slot := range ch.Slots {
		if slot.Ownership != read.Ownership || slot.Owner != read.Owner || slot.Whole != read.Whole {
			return fmt.Errorf("plan %s: check %%t%d takes %%t%d as its left operand with mismatched ownership", plan, ch.Result, ev.Result)
		}
		if !compatible(slot.Type, read.Type) {
			return fmt.Errorf("plan %s: check %%t%d slot %d of type %s does not fit its left operand %%t%d of type %s", plan, ch.Result, s, slot.Type, ev.Result, read.Type)
		}
	}
	return nil
}

// validateDense checks that the node word names binds the ID that follows
// every node before it.
func validateDense(plan, word string, id OutcomeID, next int) error {
	if id != OutcomeID(next) {
		return fmt.Errorf("plan %s: %s has result ID %d where %d is next; IDs must be dense in execution order", plan, word, id, next)
	}
	return nil
}

// sideRole is how a side's slots meet those of its selection.
type sideRole int

const (
	// pairs is a side of a first or a last's final side, where its value is
	// read: it has the selection's slots, and one of one slot repeats it with
	// an align.
	pairs sideRole = iota
	// gates is a side before the final one of a value last, or one whose
	// first or last has no value: it has the selection's slots, or one, which
	// gates every slot.
	gates
	// folds is a side before a next in the last a gate takes: it yields one
	// bit, and one of several slots ends with an all.
	folds
)

// validateLast checks a last, named as an error names it, whose sides start
// at sideStart: at least two sides, numbered in execution order, the widest
// with its slots. Every side before the final one is only tested and can fail,
// since the next after one that cannot would always run; validateTested holds
// an eval to that. Such a side gates the final one, or folds into one bit as
// gateList says; the final side pairs, or gates where the last has no value.
func validateLast(plan, name string, sideStart int, l *Last, gateList bool, compatible func(target, outcome Type) bool) error {
	if len(l.Types) == 0 {
		return fmt.Errorf("plan %s: %s has no type", plan, name)
	}
	if len(l.Sides) < 2 {
		return fmt.Errorf("plan %s: %s has %d sides and needs a next", plan, name, len(l.Sides))
	}

	final := len(l.Sides) - 1
	sideID, widest := sideStart, 0
	for i, side := range l.Sides {
		role := pairs
		switch {
		case i < final && gateList:
			role = folds
		case i < final || !HasValue(l.Types):
			role = gates
		}
		if err := validateSide(plan, name, "last", i, sideID, side, role, l.Types, compatible); err != nil {
			return err
		}
		if first, isFirst := sideValue(side).(*First); isFirst && i < final && !first.MayFail() {
			return fmt.Errorf("plan %s: the first in side %d of %s cannot fail, so the next after it would always run", plan, i+1, name)
		}
		sideID += sideOutcomes(side)
		widest = max(widest, SlotCount(sideValue(side)))
	}

	return validateWidest(plan, name, len(l.Types), widest)
}

// validateFirst checks a first whose outcome is id, and its sides, numbered
// after it in execution order.
func validateFirst(plan string, id int, f *First, compatible func(target, outcome Type) bool) error {
	if err := validateDense(plan, "first", f.Result, id); err != nil {
		return err
	}
	return validateFirstSides(plan, fmt.Sprintf("first %%t%d", id), id+1, f, compatible)
}

// validateFirstSides checks a first, named as an error names it, whose sides
// start at sideStart: at least two, the widest with its slots, each pairing
// with its types, or gating where the first has no value. A side a fallback
// follows runs it where it fails, so it must be able to fail, and the last
// side has nothing to fall back to.
func validateFirstSides(plan, name string, sideStart int, f *First, compatible func(target, outcome Type) bool) error {
	if len(f.Types) == 0 {
		return fmt.Errorf("plan %s: %s has no type", plan, name)
	}
	if len(f.Sides) < 2 {
		return fmt.Errorf("plan %s: %s has %d sides and needs a fallback", plan, name, len(f.Sides))
	}

	role := pairs
	if !HasValue(f.Types) {
		role = gates
	}
	sideID, widest := sideStart, 0
	for i, side := range f.Sides {
		if err := validateSide(plan, name, "first", i, sideID, side, role, f.Types, compatible); err != nil {
			return err
		}
		if i < len(f.Sides)-1 && !sideMayFail(side) {
			return fmt.Errorf("plan %s: side %%t%d of %s cannot fail, so the fallback after it would never run", plan, sideID, name)
		}
		sideID += sideOutcomes(side)
		widest = max(widest, SlotCount(sideValue(side)))
	}
	return validateWidest(plan, name, len(f.Types), widest)
}

// validateWidest checks the rule a first and a last share: a selection, named
// as an error names it, has as many slots as its widest side, since a side of
// one slot gates or is repeated into every slot, and none has more.
func validateWidest(plan, name string, slots, widest int) error {
	if widest != slots {
		return fmt.Errorf("plan %s: %s has %d slots, and its widest side has %d", plan, name, slots, widest)
	}
	return nil
}

// validateUse checks node, named as an error names it, against reader, which
// only tests it where tested says so: a first or a last has no value in any
// slot where its reader only tests it, and a value in every slot where its
// reader takes its value. An eval, a check or an align always has a value.
func validateUse(plan, name, reader string, node Node, tested bool) error {
	var types []Type
	switch n := node.(type) {
	case *First:
		types = n.Types
	case *Last:
		types = n.Types
	default:
		return nil
	}

	for k, t := range types {
		_, none := t.(NoValue)
		switch {
		case tested && !none:
			return fmt.Errorf("plan %s: %s has a value in slot %d, and %s only tests it", plan, name, k, reader)
		case !tested && none:
			return fmt.Errorf("plan %s: %s has no value in slot %d, and %s takes its value", plan, name, k, reader)
		}
	}
	return nil
}

// sideOutcomes counts the outcomes a side's nodes bind, as Outcomes counts a
// node's.
func sideOutcomes(side []Node) int {
	total := 0
	for _, node := range side {
		total += Outcomes(node)
	}
	return total
}

// validateSide checks side i of a selection that an error names sel, of the
// kind word, whose nodes start at sideID: a region whose last node is its
// value, after the selections of a check there, and whose only other node is
// the one an align repeats or an all folds, just before it. role says how its
// slots meet types, the selection's.
func validateSide(plan, sel, word string, i, sideID int, side []Node, role sideRole, types []Type, compatible func(target, outcome Type) bool) error {
	if len(side) == 0 {
		return fmt.Errorf("plan %s: side %d of %s is empty", plan, i+1, sel)
	}
	at := sourceIndex(side)
	if at < 0 {
		return fmt.Errorf("plan %s: %s ends side %d of %s, which holds 1 nodes, and names the one node before it", plan, namerString(side[0]), i+1, sel)
	}

	source, before := side[at], side[:at]
	sourceID := sideID + sideOutcomes(before)
	name := sideName(i, sourceID, source)
	roots, children, err := validateRegionTree(plan, side[:at+1])
	if err != nil {
		return err
	}
	if len(roots) != 1 {
		return fmt.Errorf("plan %s: %s of %s holds %d nodes, and only an align, an all, a check or an eval names a node before it", plan, name, sel, len(side))
	}
	if _, err := validateSelectionNodes(plan, sideID, before, children, compatible); err != nil {
		return err
	}
	if err := validateUse(plan, name+" of "+sel, "the "+word, source, role != pairs); err != nil {
		return err
	}

	switch v := sideValue(side).(type) {
	case *Align:
		if role != pairs {
			return fmt.Errorf("plan %s: %s of %s ends with an align, and only a side that pairs repeats a slot", plan, name, sel)
		}
		got, err := validateAlign(plan, sel, word, i, sourceID, source, children[source], v, compatible)
		if err != nil {
			return err
		}
		return validateSideSlots(plan, name, sel, word, got, role, types, compatible)
	case *All:
		if role != folds {
			return fmt.Errorf("plan %s: %s of %s ends with an all, and only a side before a next in the last a gate takes folds", plan, name, sel)
		}
		return validateAll(plan, sel, word, i, sourceID, source, children[source], v, compatible)
	}

	got, err := validateSideNode(plan, sel, word, i, sourceID, source, children[source], false, compatible)
	if err != nil {
		return err
	}
	return validateSideSlots(plan, name, sel, word, got, role, types, compatible)
}

// namerString names an align or an all as an error names it, by its outcome.
func namerString(node Node) string {
	if all, isAll := node.(*All); isAll {
		return fmt.Sprintf("all %%t%d", all.Result)
	}
	return fmt.Sprintf("align %%t%d", node.(*Align).Result)
}

// sideName is how an error names side i, whose first node is node, bound at
// id: by that outcome, and a selection, which may bind none, by its place.
func sideName(i, id int, node Node) string {
	switch node.(type) {
	case *First:
		return fmt.Sprintf("the first in side %d", i+1)
	case *Last:
		return fmt.Sprintf("the last in side %d", i+1)
	}
	return fmt.Sprintf("side %%t%d", id)
}

// validateSideSlots checks the slot types got of side name against types,
// those of the selection sel of the kind word, as role says they meet: a side
// that pairs has every slot, each fitting its type; one that gates has every
// slot or one; one that folds has one.
func validateSideSlots(plan, name, sel, word string, got []Type, role sideRole, types []Type, compatible func(target, outcome Type) bool) error {
	switch role {
	case folds:
		if len(got) != 1 {
			return fmt.Errorf("plan %s: %s of %s has %d slots before a next, and no all folds them into one bit", plan, name, sel, len(got))
		}
		return nil
	case gates:
		if len(got) != 1 && len(got) != len(types) {
			return fmt.Errorf("plan %s: %s of %s has %d slots, and the %s has %d", plan, name, sel, len(got), word, len(types))
		}
		return nil
	}

	if len(got) != len(types) {
		return fmt.Errorf("plan %s: %s of %s has %d slots, and the %s has %d", plan, name, sel, len(got), word, len(types))
	}
	for k := range types {
		if !compatible(types[k], got[k]) {
			return fmt.Errorf("plan %s: %s of type %s does not fit %s of type %s", plan, name, typesString(got), sel, typesString(types))
		}
	}
	return nil
}

// validateSideNode checks node, the value of side i of a selection sel of the
// kind word, or the node an align or an all there names, as binds says, whose
// outcome is id, after before, its selections. It is an eval, a check, or
// a selection of the other kind, whose sides follow; a selection binds id
// where an align or an all names it, and none where it is the side's value.
// It returns the node's slot types.
func validateSideNode(plan, sel, word string, i, id int, node Node, direct []Node, binds bool, compatible func(target, outcome Type) bool) ([]Type, error) {
	switch n := node.(type) {
	case *Eval:
		return slotTypes(n.Slots), validateEval(plan, id, n, direct)
	case *Check:
		return slotTypes(n.Slots), validateCheck(plan, id, n, direct, compatible)
	case *First:
		if word == "first" {
			break
		}
		nested := fmt.Sprintf("the first in side %d of %s", i+1, sel)
		sideStart, err := validateNestedResult(plan, nested, word, n.Result, id, binds)
		if err != nil {
			return nil, err
		}
		return n.Types, validateFirstSides(plan, nested, sideStart, n, compatible)
	case *Last:
		if word == "last" {
			break
		}
		nested := fmt.Sprintf("the last in side %d of %s", i+1, sel)
		sideStart, err := validateNestedResult(plan, nested, word, n.Result, id, binds)
		if err != nil {
			return nil, err
		}
		return n.Types, validateLast(plan, nested, sideStart, n, false, compatible)
	}

	kinds := "check, eval or first"
	if word == "first" {
		kinds = "eval, check or last"
	}
	return nil, fmt.Errorf("plan %s: side %d of %s is %T, which is no %s", plan, i+1, sel, node, kinds)
}

// validateNestedResult checks the outcome a selection nested in a side of a
// selection of the kind word binds, which an error names nested: id where an
// align or an all names it, as binds says, and none where it is the side's
// value. It returns the ID its own sides start at.
func validateNestedResult(plan, nested, word string, result OutcomeID, id int, binds bool) (int, error) {
	if !binds {
		if result != NoOutcome {
			return 0, fmt.Errorf("plan %s: %s binds outcome %%t%d, and a side of a %s binds none unless an align or an all names it", plan, nested, result, word)
		}
		return id, nil
	}
	if result == NoOutcome {
		return 0, fmt.Errorf("plan %s: %s binds no outcome, and the node after it names it", plan, nested)
	}
	return id + 1, validateDense(plan, nested, result, id)
}

// validateAlign checks an align that ends side i of a selection sel of the
// kind word: it repeats the one slot of source, the node just before it,
// whose outcome is sourceID after before, its selections, over at least two
// types, each a value that slot fits. It returns the align's types.
func validateAlign(plan, sel, word string, i, sourceID int, source Node, before []Node, a *Align, compatible func(target, outcome Type) bool) ([]Type, error) {
	got, err := validateNamedSource(plan, sel, word, "align", i, sourceID, source, before, a.Result, a.Source, compatible)
	if err != nil {
		return nil, err
	}
	if len(got) != 1 {
		return nil, fmt.Errorf("plan %s: align %%t%d repeats %%t%d, which has %d slots", plan, a.Result, a.Source, len(got))
	}
	if len(a.Types) < 2 {
		return nil, fmt.Errorf("plan %s: align %%t%d has %d types, and repeats a slot over several", plan, a.Result, len(a.Types))
	}
	if !HasValue(a.Types) {
		return nil, fmt.Errorf("plan %s: align %%t%d has a slot with no value, and repeats a value", plan, a.Result)
	}
	for _, t := range a.Types {
		if !compatible(t, got[0]) {
			return nil, fmt.Errorf("plan %s: align %%t%d of type %s does not fit %%t%d of type %s", plan, a.Result, typesString(a.Types), a.Source, got[0].String())
		}
	}
	return a.Types, nil
}

// validateAll checks an all that ends side i of a selection sel of the kind
// word: it folds the slots of source, the node just before it, whose outcome
// is sourceID after before, its selections, which has several and can
// fail.
func validateAll(plan, sel, word string, i, sourceID int, source Node, before []Node, all *All, compatible func(target, outcome Type) bool) error {
	got, err := validateNamedSource(plan, sel, word, "all", i, sourceID, source, before, all.Result, all.Source, compatible)
	if err != nil {
		return err
	}
	if len(got) < 2 {
		return fmt.Errorf("plan %s: all %%t%d folds %%t%d, which has %d slot, already one bit", plan, all.Result, all.Source, len(got))
	}
	if !source.(Outcome).MayFail() {
		return fmt.Errorf("plan %s: all %%t%d folds %%t%d, which cannot fail, so the next after it would always run", plan, all.Result, all.Source)
	}
	return nil
}

// validateNamedSource checks source, the node that namer, an align or an all,
// names from the end of side i of a selection sel of the kind word, whose
// outcome is sourceID after before, its selections: namer names it by that
// outcome, and binds id after the source's outcomes. It returns the source's
// slot types.
func validateNamedSource(plan, sel, word, namer string, i, sourceID int, source Node, before []Node, id, named OutcomeID, compatible func(target, outcome Type) bool) ([]Type, error) {
	types, err := validateSideNode(plan, sel, word, i, sourceID, source, before, true, compatible)
	if err != nil {
		return nil, err
	}
	if bound, _ := result(source); bound != named {
		return nil, fmt.Errorf("plan %s: %s %%t%d names %%t%d, and the node before it binds %%t%d", plan, namer, id, named, bound)
	}
	return types, validateDense(plan, namer, id, sourceID+Outcomes(source))
}

// ValidatePrint runs on every print plan before lowering (plan §14.1,
// §14.12): the invocation takes the outcomes in evaluation order, each exactly
// once, so the line reads as its evals run and none goes unprinted or prints
// twice. A print of literals alone has no evals.
func ValidatePrint(p *PrintPlan) error {
	if err := validateHead(p.Head); err != nil {
		return err
	}
	if len(p.Args) == 0 {
		return fmt.Errorf("plan %s has no arguments", p.Label)
	}
	for i, ev := range p.Evals {
		if err := validateEval(p.Label, i, ev, nil); err != nil {
			return err
		}
		if ev.MayFail() {
			return fmt.Errorf("plan %s: print takes %%t%d, which may fail, and a print resolves no failed access yet", p.Label, i)
		}
	}

	next := OutcomeID(0)
	for _, arg := range p.Args {
		if arg.Literal != nil {
			continue
		}
		if arg.Outcome != next {
			return fmt.Errorf("plan %s: print takes %%t%d where %%t%d is next in evaluation order", p.Label, arg.Outcome, next)
		}
		next++
	}
	if int(next) != len(p.Evals) {
		return fmt.Errorf("plan %s: print takes %d of %d outcomes", p.Label, next, len(p.Evals))
	}

	return nil
}

func validateHead(h Head) error {
	if h.Label == "" {
		return fmt.Errorf("plan has no label")
	}
	if h.Source == "" {
		return fmt.Errorf("plan %s has no source rendering", h.Label)
	}
	return nil
}

// validateEval checks an eval whose outcome is i, with direct, its direct
// selection nodes: well-formed slots, valid checked-eval selections, borrows
// as validateBorrows allows them, Checked matching whether Expr is itself a
// checked read, one slot for a checked read, and no un-split checked accesses
// outside Selections.
func validateEval(plan string, i int, ev *Eval, direct []Node) error {
	if ev.Result != OutcomeID(i) {
		return fmt.Errorf("plan %s: eval %d has result ID %d; IDs must be dense in execution order", plan, i, ev.Result)
	}
	if len(ev.Slots) == 0 {
		return fmt.Errorf("plan %s: eval %%t%d has no output slots", plan, i)
	}

	node := fmt.Sprintf("eval %%t%d", i)
	if err := validateSlots(plan, node, ev.Slots); err != nil {
		return err
	}
	if len(ev.Selections) != len(direct) {
		return fmt.Errorf("plan %s: eval %%t%d has %d selections, and %d nodes precede it", plan, ev.Result, len(ev.Selections), len(direct))
	}
	if err := validateEvalSelectionRefs(plan, ev, direct); err != nil {
		return err
	}
	if err := validateBorrows(plan, ev, direct); err != nil {
		return err
	}

	selections := make(map[ast.Expression]bool, len(ev.Selections))
	for _, sel := range ev.Selections {
		selections[sel.Expr] = true
	}
	if readExpr, isReadExpr := ev.Expr.(*ast.ArrayRangeExpression); isReadExpr {
		if !ev.Checked {
			return fmt.Errorf("plan %s: %s holds a checked access and is not marked checked", plan, node)
		}
		if len(ev.Slots) != 1 {
			return fmt.Errorf("plan %s: %s has %d slots, and a checked read has 1", plan, node, len(ev.Slots))
		}
		if err := validateNoAccesses(plan, node, readExpr.Array, selections); err != nil {
			return err
		}
		return validateNoAccesses(plan, node, readExpr.Range, selections)
	}
	if ev.Checked {
		return fmt.Errorf("plan %s: %s is marked checked and is not a checked read", plan, node)
	}
	return validateNoAccesses(plan, node, ev.Expr, selections)
}

// validateBorrows checks the borrowed slots of ev, whose selections direct
// evaluates. Each borrows from the binding that owns what ev reads, whole
// exactly where ev reads the name itself. A read of a row borrows only from a
// borrowed row, since an owned one is released once it is read.
func validateBorrows(plan string, ev *Eval, direct []Node) error {
	owner, _ := OwnerOf(ev.Expr)
	_, isName := ev.Expr.(*ast.Identifier)
	for s, slot := range ev.Slots {
		if slot.Ownership != Borrowed {
			continue
		}
		if slot.Owner != owner {
			return fmt.Errorf("plan %s: eval %%t%d slot %d borrows from %s, which does not own what it reads", plan, ev.Result, s, slot.Owner)
		}
		if slot.Whole != isName {
			return fmt.Errorf("plan %s: eval %%t%d slot %d has whole %t for its borrow from %s, and only a read of the name itself is whole", plan, ev.Result, s, slot.Whole, slot.Owner)
		}
	}

	read, isReadExpr := ev.Expr.(*ast.ArrayRangeExpression)
	if !isReadExpr || ev.Slots[0].Ownership != Borrowed {
		return nil
	}
	for j, sel := range ev.Selections {
		if sel.Expr == read.Array && direct[j].(*Eval).Slots[0].Ownership != Borrowed {
			return fmt.Errorf("plan %s: eval %%t%d borrows from %s through %%t%d, which is not borrowed", plan, ev.Result, owner, sel.Outcome)
		}
	}
	return nil
}

// validateEvalSelectionRefs checks that an eval's selections are the checked
// reads its expression holds below operators, range bounds, or read operands,
// in source order, each bound to the checked eval evaluating that exact AST
// occurrence.
func validateEvalSelectionRefs(plan string, ev *Eval, direct []Node) error {
	held := EvalSelections(ev.Expr)
	if len(held) != len(ev.Selections) {
		return fmt.Errorf("plan %s: eval %%t%d has %d selections, and its expression holds %d checked reads", plan, ev.Result, len(ev.Selections), len(held))
	}
	for j, sel := range ev.Selections {
		if sel.Expr != held[j].Expr {
			return fmt.Errorf("plan %s: eval %%t%d names %%t%d for %s, where its expression holds %s", plan, ev.Result, sel.Outcome, sel.Expr, held[j].Expr)
		}
		if err := validateSelectionTested(plan, ev, sel, held[j].Tested); err != nil {
			return err
		}
		selEval := direct[j].(*Eval)
		if selEval.Expr != sel.Expr {
			return fmt.Errorf("plan %s: eval %%t%d binds %%t%d to %s, where eval %%t%d evaluates %s", plan, ev.Result, sel.Outcome, sel.Expr, selEval.Result, selEval.Expr)
		}
	}
	return nil
}

// validateSlots checks the slots of node, an eval or a check named as an
// error names it: each has a type, which is a value, and names an owner and
// is marked whole only when borrowed.
func validateSlots(plan, node string, slots []Slot) error {
	for s, slot := range slots {
		if slot.Type == nil {
			return fmt.Errorf("plan %s: %s slot %d has no type", plan, node, s)
		}
		if _, none := slot.Type.(NoValue); none {
			return fmt.Errorf("plan %s: %s slot %d has no value, and only a first or a last that is only tested has none", plan, node, s)
		}
		switch slot.Ownership {
		case Unmanaged, Owned:
			if slot.Owner != "" {
				return fmt.Errorf("plan %s: %s slot %d names owner %s but is not borrowed", plan, node, s, slot.Owner)
			}
			if slot.Whole {
				return fmt.Errorf("plan %s: %s slot %d is marked whole but is not borrowed", plan, node, s)
			}
		case Borrowed:
			if slot.Owner == "" {
				return fmt.Errorf("plan %s: %s slot %d is borrowed from no owner", plan, node, s)
			}
		default:
			return fmt.Errorf("plan %s: %s slot %d has unknown ownership %d", plan, node, s, slot.Ownership)
		}
	}
	return nil
}

// validateNoAccesses checks plan §14.15 & §14.25: expr holds no checked access
// outside selections (every checked access must be its own checked eval), and
// none in a literal cell, a scope no plan node records.
func validateNoAccesses(plan, node string, expr ast.Expression, selections map[ast.Expression]bool) error {
	outcome, cell := checkedAccesses(expr, false, selections)
	if cell > 0 {
		return fmt.Errorf("plan %s: %s holds a checked access in a literal cell, a scope no plan node records", plan, node)
	}
	if outcome > 0 {
		return fmt.Errorf("plan %s: %s holds an un-split checked access", plan, node)
	}
	return nil
}

// checkedAccesses counts expr's checked accesses outside selections by the
// region that resolves a failed one (plan §9): the eval's outcome, or a
// literal cell around the access.
func checkedAccesses(expr ast.Expression, inCell bool, selections map[ast.Expression]bool) (outcome, cell int) {
	if selections[expr] {
		return 0, 0
	}
	switch expr.(type) {
	case *ast.ArrayRangeExpression:
		if inCell {
			cell++
		} else {
			outcome++
		}
	case *ast.ArrayLiteral:
		inCell = true
	}

	for _, child := range ast.ExprChildren(expr) {
		childOutcome, childCell := checkedAccesses(child, inCell, selections)
		outcome += childOutcome
		cell += childCell
	}
	return outcome, cell
}

// validateOutcomes checks that each mapping takes an outcome slot a value
// binds, no two the same, and returns each slot's type. Validate runs it
// before checking any mapping further: a moved borrow asks whether the
// mapping that replaces its owner may skip, and that mapping may come later.
func (p *AssignPlan) validateOutcomes() ([]Type, error) {
	types := make([]Type, len(p.Commit))
	consumed := make(map[OutcomeRef]bool, len(p.Commit))
	for i, m := range p.Commit {
		outcome, err := p.outcomeType(m.Outcome)
		if err != nil {
			return nil, err
		}
		if consumed[m.Outcome] {
			return nil, fmt.Errorf("plan %s: outcome %%t%d slot %d consumed twice", p.Label, m.Outcome.Outcome, m.Outcome.Slot)
		}
		consumed[m.Outcome] = true
		types[i] = outcome
	}
	return types, nil
}

func (p *AssignPlan) validateMapping(m Mapping, outcome Type, compatible func(target, outcome Type) bool) error {
	sources := p.sources(m.Outcome)
	if len(m.Transfers) != len(sources) {
		return fmt.Errorf("plan %s: target %s = %%t%d slot %d has %d transfers for the %d nodes that can supply it",
			p.Label, targetString(m.Target), m.Outcome.Outcome, m.Outcome.Slot, len(m.Transfers), len(sources))
	}
	if err := p.validateSkipPolicy(m); err != nil {
		return err
	}
	switch m.Target.Kind {
	case LocalTarget:
		return p.validateBinding(m, outcome, sources, compatible)
	case OutputTarget:
		if p.Func == "" {
			return fmt.Errorf("plan %s: output target %s outside a function body", p.Label, m.Target.Name)
		}
		if m.Target.Fresh {
			return fmt.Errorf("plan %s: output target %s is fresh", p.Label, m.Target.Name)
		}
		return p.validateBinding(m, outcome, sources, compatible)
	case DiscardTarget:
		if m.Target.Name != "" || m.Target.Type != nil || m.Target.TypeOwnsHeap || m.Target.Fresh || m.Target.HoldsHeap {
			return fmt.Errorf("plan %s: discard target carries a name, type, or binding state", p.Label)
		}
		for _, transfer := range m.Transfers {
			if transfer != Store {
				return fmt.Errorf("plan %s: discard of %%t%d slot %d carries a transfer", p.Label, m.Outcome.Outcome, m.Outcome.Slot)
			}
		}
	default:
		return fmt.Errorf("plan %s: unknown target kind %d", p.Label, m.Target.Kind)
	}

	return nil
}

// validateSkipPolicy checks plan §9: a binding whose mapping may not commit
// keeps its value, or holds zero when it is fresh, and no other mapping
// carries a policy.
func (p *AssignPlan) validateSkipPolicy(m Mapping) error {
	want := NoSkipPolicy
	if m.Target.binds() && p.mayNotCommit(m) {
		want = KeepOnSkip
		if m.Target.Fresh {
			want = ZeroOnSkip
		}
	}
	if m.OnSkip != want {
		return fmt.Errorf("plan %s: target %s = %%t%d slot %d has skip policy %s; its outcome and target require %s",
			p.Label, targetString(m.Target), m.Outcome.Outcome, m.Outcome.Slot, m.OnSkip, want)
	}

	return nil
}

// validateBinding checks a local or output mapping: a named target of a
// compatible type that takes its outcome, from each node that can supply it,
// by the derived transfer. Its sources store, or none does: whether the
// binding holds heap once the statement ends is fixed before it runs,
// whichever source yields.
func (p *AssignPlan) validateBinding(m Mapping, outcome Type, sources []source, compatible func(target, outcome Type) bool) error {
	if m.Target.Name == "" {
		return fmt.Errorf("plan %s: binding target has no name", p.Label)
	}
	if m.Target.HoldsHeap && m.Target.Fresh {
		return fmt.Errorf("plan %s: fresh target %s holds a value", p.Label, m.Target.Name)
	}
	if !compatible(m.Target.Type, outcome) {
		return fmt.Errorf("plan %s: target %s %s mapped to incompatible outcome %%t%d slot %d of type %s",
			p.Label, m.Target.Type.String(), m.Target.Name, m.Outcome.Outcome, m.Outcome.Slot, outcome.String())
	}

	for i, src := range sources {
		if err := p.validateSourceTransfer(m, src, m.Transfers[i], len(sources) == 1); err != nil {
			return err
		}
	}
	if slices.Contains(m.Transfers, Store) && (slices.Contains(m.Transfers, Copy) || slices.Contains(m.Transfers, Move)) {
		return fmt.Errorf("plan %s: target %s stores from one source and takes heap from another, so whether it holds heap would depend on which yields", p.Label, m.Target.Name)
	}
	return nil
}

// validateSourceTransfer pins the transfer Elaborate must have derived for
// one node that can supply m's value (plan §8, §14.20-22); alone says it is
// the only one. A heap transfer into a target declared non-owning is legal:
// the binding then holds heap state the next statement reads back.
func (p *AssignPlan) validateSourceTransfer(m Mapping, src source, transfer Transfer, alone bool) error {
	slot := src.slot()
	want := Store
	switch slot.Ownership {
	case Owned:
		want = Move
	case Borrowed:
		if transfer == Move {
			if !slot.Whole {
				return fmt.Errorf("plan %s: target %s takes %s's old value through %%t%d, which borrows only part of it", p.Label, m.Target.Name, slot.Owner, src.ref.Outcome)
			}
			if !alone {
				return fmt.Errorf("plan %s: target %s takes %s's old value from %%t%d, one side of a first, which supplies it on one path only", p.Label, m.Target.Name, slot.Owner, src.ref.Outcome)
			}
			replacement, replaced := p.replacement(slot.Owner)
			if !replaced {
				return fmt.Errorf("plan %s: target %s takes %s's old value, but %s is not replaced in this group", p.Label, m.Target.Name, slot.Owner, slot.Owner)
			}
			if p.maySkip(m) || p.maySkip(replacement) {
				return fmt.Errorf("plan %s: target %s takes %s's old value, but one of the two mappings may skip without the other", p.Label, m.Target.Name, slot.Owner)
			}
			return nil
		}
		want = Copy
	default:
		if m.Target.TypeOwnsHeap {
			want = Copy
		}
	}
	if transfer != want {
		return fmt.Errorf("plan %s: target %s = %%t%d slot %d uses transfer %s; ownership requires %s",
			p.Label, m.Target.Name, src.ref.Outcome, src.ref.Slot, transfer, want)
	}

	return nil
}

// replacement returns the mapping that replaces the value name holds.
func (p *AssignPlan) replacement(name string) (Mapping, bool) {
	for _, m := range p.Commit {
		if m.Target.binds() && m.Target.Name == name && m.Target.HoldsHeap {
			return m, true
		}
	}
	return Mapping{}, false
}

// validateReleases checks plan §14.19-21: every owned outcome and every
// replaced held value is consumed or released exactly once, on each path. An
// owned slot feeds one mapping, which an align repeating it would break. An
// owned outcome a binding takes where it yields is released where it fails,
// and where its node built it but did not need it; one that is only tested is
// released whether or not it yielded.
func (p *AssignPlan) validateReleases(replaced map[string]bool) error {
	taken := make(map[string]int, len(replaced))
	consumed := make(map[OutcomeRef]bool)
	needDiscardDrop := make(map[OutcomeRef]bool)
	needSkipDrop := make(map[OutcomeRef]bool)
	needUnneededDrop := make(map[OutcomeRef]bool)
	partial := p.partialNeeds()
	for _, m := range p.Commit {
		for i, src := range p.sources(m.Outcome) {
			slot := src.slot()
			// Only a moved borrow takes its owner's old value; moving an owned
			// outcome does not itself take the target's old value.
			if slot.Ownership == Borrowed && m.Transfers[i] == Move {
				taken[slot.Owner]++
			}
			if slot.Ownership != Owned {
				continue
			}
			if consumed[src.ref] {
				return fmt.Errorf("plan %s: owned outcome %%t%d slot %d feeds a second mapping, and an owned value has one consumer", p.Label, src.ref.Outcome, src.ref.Slot)
			}
			consumed[src.ref] = true
			if m.Target.Kind == DiscardTarget {
				needDiscardDrop[src.ref] = true
				continue
			}
			if _, isCheck := src.node.(*Check); isCheck {
				needSkipDrop[src.ref] = true
			}
			if unneeded(src, partial) {
				needUnneededDrop[src.ref] = true
			}
		}
	}
	for owner, n := range taken {
		if n > 1 {
			return fmt.Errorf("plan %s: %s's old value is taken by %d targets", p.Label, owner, n)
		}
	}

	wantRead, wantExit := p.selectionReleases()
	needReadDrop := make(map[OutcomeRef]bool, len(wantRead))
	for _, ref := range wantRead {
		needReadDrop[ref] = true
	}
	droppedRead := make(map[OutcomeRef]bool, len(p.Read))
	for _, ref := range p.Read {
		if !needReadDrop[ref] {
			return fmt.Errorf("plan %s: read-drop of %%t%d slot %d, which is not a non-taken owned selection", p.Label, ref.Outcome, ref.Slot)
		}
		if droppedRead[ref] {
			return fmt.Errorf("plan %s: read selection %%t%d slot %d dropped twice", p.Label, ref.Outcome, ref.Slot)
		}
		droppedRead[ref] = true
	}
	for ref := range needReadDrop {
		if !droppedRead[ref] {
			return fmt.Errorf("plan %s: owned selection %%t%d slot %d is never released after its reader", p.Label, ref.Outcome, ref.Slot)
		}
	}

	needExitDrop := make(map[OutcomeRef]bool, len(wantExit))
	for _, ref := range wantExit {
		needExitDrop[ref] = true
	}
	droppedExit := make(map[OutcomeRef]bool, len(p.Exit))
	for _, ref := range p.Exit {
		if !needExitDrop[ref] {
			return fmt.Errorf("plan %s: exit-drop of %%t%d slot %d, which no later selection's failure exit leaves live", p.Label, ref.Outcome, ref.Slot)
		}
		if droppedExit[ref] {
			return fmt.Errorf("plan %s: exit-drop of %%t%d slot %d dropped twice", p.Label, ref.Outcome, ref.Slot)
		}
		droppedExit[ref] = true
	}
	for ref := range needExitDrop {
		if !droppedExit[ref] {
			return fmt.Errorf("plan %s: live owned selection %%t%d slot %d is never released on a later selection's failure exit", p.Label, ref.Outcome, ref.Slot)
		}
	}

	needTestDrop := make(map[OutcomeRef]bool)
	for _, sup := range p.tests() {
		id, _ := result(sup)
		for i, slot := range sup.slots() {
			if slot.Ownership == Owned {
				needTestDrop[OutcomeRef{Outcome: id, Slot: i}] = true
			}
		}
	}
	droppedTested := make(map[OutcomeRef]bool)
	for _, ref := range p.Tested {
		if !needTestDrop[ref] {
			return fmt.Errorf("plan %s: drop of %%t%d slot %d, which is not an owned outcome that is only tested", p.Label, ref.Outcome, ref.Slot)
		}
		if droppedTested[ref] {
			return fmt.Errorf("plan %s: tested %%t%d slot %d dropped twice", p.Label, ref.Outcome, ref.Slot)
		}
		droppedTested[ref] = true
	}
	for ref := range needTestDrop {
		if !droppedTested[ref] {
			return fmt.Errorf("plan %s: owned outcome %%t%d slot %d, which is only tested, is never released", p.Label, ref.Outcome, ref.Slot)
		}
	}

	droppedSkipped := make(map[OutcomeRef]bool)
	for _, ref := range p.Skipped {
		if !needSkipDrop[ref] {
			return fmt.Errorf("plan %s: skip-path drop of %%t%d slot %d, which is not an owned outcome a binding takes only where it yields", p.Label, ref.Outcome, ref.Slot)
		}
		if droppedSkipped[ref] {
			return fmt.Errorf("plan %s: skipped %%t%d slot %d dropped twice", p.Label, ref.Outcome, ref.Slot)
		}
		droppedSkipped[ref] = true
	}
	droppedUnneeded := make(map[OutcomeRef]bool)
	for _, ref := range p.Unneeded {
		if !needUnneededDrop[ref] {
			return fmt.Errorf("plan %s: unneeded drop of %%t%d slot %d, which is not an owned slot a binding takes that its node builds with others it may need", p.Label, ref.Outcome, ref.Slot)
		}
		if droppedUnneeded[ref] {
			return fmt.Errorf("plan %s: unneeded %%t%d slot %d dropped twice", p.Label, ref.Outcome, ref.Slot)
		}
		droppedUnneeded[ref] = true
	}
	droppedDiscarded := make(map[OutcomeRef]bool)
	for _, ref := range p.Discarded {
		if !needDiscardDrop[ref] {
			return fmt.Errorf("plan %s: drop of %%t%d slot %d, which is not a discarded owned outcome", p.Label, ref.Outcome, ref.Slot)
		}
		if droppedDiscarded[ref] {
			return fmt.Errorf("plan %s: %%t%d slot %d dropped twice", p.Label, ref.Outcome, ref.Slot)
		}
		droppedDiscarded[ref] = true
	}
	droppedTarget := make(map[string]bool)
	for _, name := range p.Replaced {
		if !replaced[name] {
			return fmt.Errorf("plan %s: drop of %s's old value, but %s holds no replaced value", p.Label, name, name)
		}
		if taken[name] > 0 {
			return fmt.Errorf("plan %s: %s's old value is both taken and dropped", p.Label, name)
		}
		if droppedTarget[name] {
			return fmt.Errorf("plan %s: %s's old value dropped twice", p.Label, name)
		}
		droppedTarget[name] = true
	}

	for ref := range needDiscardDrop {
		if !droppedDiscarded[ref] {
			return fmt.Errorf("plan %s: discarded owned outcome %%t%d slot %d is never released", p.Label, ref.Outcome, ref.Slot)
		}
	}
	for ref := range needSkipDrop {
		if !droppedSkipped[ref] {
			return fmt.Errorf("plan %s: owned outcome %%t%d slot %d is never released where it fails", p.Label, ref.Outcome, ref.Slot)
		}
	}
	for ref := range needUnneededDrop {
		if !droppedUnneeded[ref] {
			return fmt.Errorf("plan %s: owned outcome %%t%d slot %d is never released where its node built it and it was not needed", p.Label, ref.Outcome, ref.Slot)
		}
	}
	for name := range replaced {
		if taken[name] == 0 && !droppedTarget[name] {
			return fmt.Errorf("plan %s: %s's old value is neither taken nor released", p.Label, name)
		}
	}

	return nil
}

// outcomeType returns the type of the outcome slot a mapping takes: a slot of
// an eval, a check, a first or a last, never of a node inside one of those or
// in a gate's condition.
func (p *AssignPlan) outcomeType(ref OutcomeRef) (Type, error) {
	if node := p.value(ref.Outcome); node != nil {
		t, inRange := outcomeSlotType(node, ref.Slot)
		if !inRange {
			return nil, fmt.Errorf("plan %s: commit references %%t%d slot %d out of range", p.Label, ref.Outcome, ref.Slot)
		}
		return t, nil
	}
	for _, node := range p.Values() {
		if holds(node, ref.Outcome) {
			bound, _ := result(node)
			return nil, fmt.Errorf("plan %s: commit references %%t%d, which sits inside %s %%t%d, whose outcome a mapping takes instead", p.Label, ref.Outcome, word(node), bound)
		}
	}
	return nil, fmt.Errorf("plan %s: commit references unknown outcome %%t%d", p.Label, ref.Outcome)
}

// word names a node's kind as the text view spells it. A plan's values are
// the only nodes it names, and Values unwraps a gate, so a gate has no word.
func word(node Node) string {
	switch node.(type) {
	case *Eval:
		return "eval"
	case *Check:
		return "check"
	case *First:
		return "first"
	case *Last:
		return "last"
	}
	panic(fmt.Sprintf("internal: no word for %T", node))
}
