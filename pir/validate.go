package pir

import (
	"fmt"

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

	slots := 0
	for _, node := range p.Values() {
		switch n := node.(type) {
		case *Eval:
			if err := validateEval(p.Label, next, n); err != nil {
				return err
			}
		case *Check:
			if err := validateCheck(p.Label, next, n); err != nil {
				return err
			}
		case *First:
			if err := validateFirst(p.Label, next, n, compatible); err != nil {
				return err
			}
		case *Last:
			if err := validateDense(p.Label, "last", n.Result, next); err != nil {
				return err
			}
			if err := validateLast(p.Label, fmt.Sprintf("last %%t%d", next), next+1, n, false, compatible); err != nil {
				return err
			}
		default:
			return fmt.Errorf("plan %s: unknown execute node %T", p.Label, node)
		}
		slots += SlotCount(node)
		next += Outcomes(node)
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

// validateGate checks what a gated plan's execute region holds beside its
// values: one condition — a check, a last, a first or an eval of any slots,
// which can fail, or the gate would never reject (validateTested holds an eval
// to that) — then the gate that takes it and admits a region. It returns the
// outcome ID the values start at. A gate anywhere else is no value, and the
// values' own validation rejects it.
func (p *AssignPlan) validateGate(compatible func(target, outcome Type) bool) (int, error) {
	gate := p.Gate()
	if gate == nil {
		return 0, nil
	}

	before := p.Execute[:len(p.Execute)-1]
	if len(before) != 1 {
		return 0, fmt.Errorf("plan %s: gate follows %d nodes and takes one condition", p.Label, len(before))
	}

	switch cond := before[0].(type) {
	case *Check:
		if err := validateCheck(p.Label, 0, cond); err != nil {
			return 0, err
		}
	case *Eval:
		if err := validateEval(p.Label, 0, cond); err != nil {
			return 0, err
		}
	case *Last:
		if err := validateDense(p.Label, "last", cond.Result, 0); err != nil {
			return 0, err
		}
		if err := validateLast(p.Label, "last %t0", 1, cond, true, compatible); err != nil {
			return 0, err
		}
	case *First:
		if err := validateFirst(p.Label, 0, cond, compatible); err != nil {
			return 0, err
		}
		if !cond.MayFail() {
			return 0, fmt.Errorf("plan %s: first %%t0 cannot fail, so the gate that takes it would never reject", p.Label)
		}
	default:
		return 0, fmt.Errorf("plan %s: gate follows %T, which is no condition", p.Label, before[0])
	}
	next := Outcomes(before[0])

	if bound, _ := result(before[0]); gate.Cond != bound {
		return 0, fmt.Errorf("plan %s: gate takes %%t%d where its condition binds %%t%d", p.Label, gate.Cond, bound)
	}
	if len(gate.Body) == 0 {
		return 0, fmt.Errorf("plan %s: gate admits an empty region", p.Label)
	}
	return next, nil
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

// validateCheck checks a check whose outcome is id: well-formed slots, at
// least one, and a checked bit that matches its operands.
func validateCheck(plan string, id int, ch *Check) error {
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
	return validateAccesses(plan, node, ch.Expr, ch.Checked)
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
	// pairs is a side of a first or a last's final side: it has the
	// selection's slots, and one of one slot repeats it with an align.
	pairs sideRole = iota
	// gates is a side before the final one of a value last: it has the
	// last's slots, or one, which gates every slot.
	gates
	// folds is a side before a next in the last a gate takes: it yields one
	// bit, and one of several slots ends with an all.
	folds
)

// validateLast checks a last, named as an error names it, whose sides start
// at sideStart: at least two sides, numbered in execution order. Every side
// before the final one is only tested and can fail, since the next after one
// that cannot would always run; validateTested holds an eval to that. Such a
// side gates the final one, or folds into one bit in the last a gate takes,
// as gateList says this one is, and the final side pairs with its types.
func validateLast(plan, name string, sideStart int, l *Last, gateList bool, compatible func(target, outcome Type) bool) error {
	if len(l.Types) == 0 {
		return fmt.Errorf("plan %s: %s has no type", plan, name)
	}
	if len(l.Sides) < 2 {
		return fmt.Errorf("plan %s: %s has %d sides and needs a next", plan, name, len(l.Sides))
	}

	final := len(l.Sides) - 1
	sideID := sideStart
	for i, side := range l.Sides {
		role := pairs
		switch {
		case i < final && gateList:
			role = folds
		case i < final:
			role = gates
		}
		if err := validateSide(plan, name, "last", i, sideID, side, role, l.Types, compatible); err != nil {
			return err
		}
		if first, isFirst := sideValue(side).(*First); isFirst && i < final && !first.MayFail() {
			return fmt.Errorf("plan %s: the first in side %d of %s cannot fail, so the next after it would always run", plan, i+1, name)
		}
		sideID += sideOutcomes(side)
	}

	return nil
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
// start at sideStart: at least two, each pairing with its types. A side a
// fallback follows runs it where it fails, so it must be able to fail, and
// the last side has nothing to fall back to.
func validateFirstSides(plan, name string, sideStart int, f *First, compatible func(target, outcome Type) bool) error {
	if len(f.Types) == 0 {
		return fmt.Errorf("plan %s: %s has no type", plan, name)
	}
	if len(f.Sides) < 2 {
		return fmt.Errorf("plan %s: %s has %d sides and needs a fallback", plan, name, len(f.Sides))
	}

	sideID := sideStart
	for i, side := range f.Sides {
		if err := validateSide(plan, name, "first", i, sideID, side, pairs, f.Types, compatible); err != nil {
			return err
		}
		if i < len(f.Sides)-1 && !sideMayFail(side) {
			return fmt.Errorf("plan %s: side %%t%d of %s cannot fail, so the fallback after it would never run", plan, sideID, name)
		}
		sideID += sideOutcomes(side)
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
// value, and whose only other node is the one an align repeats or an all
// folds, just before it. role says how its slots meet types, the selection's.
func validateSide(plan, sel, word string, i, sideID int, side []Node, role sideRole, types []Type, compatible func(target, outcome Type) bool) error {
	if len(side) == 0 {
		return fmt.Errorf("plan %s: side %d of %s is empty", plan, i+1, sel)
	}

	name := sideName(i, sideID, side[0])
	switch v := sideValue(side).(type) {
	case *Align:
		if role != pairs {
			return fmt.Errorf("plan %s: %s of %s ends with an align, and only a side that pairs repeats a slot", plan, name, sel)
		}
		got, err := validateAlign(plan, sel, word, i, sideID, side, v, compatible)
		if err != nil {
			return err
		}
		return validateSideSlots(plan, name, sel, word, got, role, types, compatible)
	case *All:
		if role != folds {
			return fmt.Errorf("plan %s: %s of %s ends with an all, and only a side before a next in the last a gate takes folds", plan, name, sel)
		}
		return validateAll(plan, sel, word, i, sideID, side, v, compatible)
	}

	if len(side) > 1 {
		return fmt.Errorf("plan %s: %s of %s holds %d nodes, and only an align or an all names the node before it", plan, name, sel, len(side))
	}
	got, err := validateSideNode(plan, sel, word, i, sideID, side[0], false, compatible)
	if err != nil {
		return err
	}
	return validateSideSlots(plan, name, sel, word, got, role, types, compatible)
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
// kind word, or the node an align or an all there names, as named says, whose
// outcome is id. It is an eval, a check, or a selection of the other kind,
// whose sides follow; a selection binds id where an align or an all names it,
// and none where it is the side's value. It returns the node's slot types.
func validateSideNode(plan, sel, word string, i, id int, node Node, named bool, compatible func(target, outcome Type) bool) ([]Type, error) {
	switch n := node.(type) {
	case *Eval:
		return slotTypes(n.Slots), validateEval(plan, id, n)
	case *Check:
		return slotTypes(n.Slots), validateCheck(plan, id, n)
	case *First:
		if word == "first" {
			break
		}
		nested := fmt.Sprintf("the first in side %d of %s", i+1, sel)
		sideStart, err := validateNestedResult(plan, nested, word, n.Result, id, named)
		if err != nil {
			return nil, err
		}
		return n.Types, validateFirstSides(plan, nested, sideStart, n, compatible)
	case *Last:
		if word == "last" {
			break
		}
		nested := fmt.Sprintf("the last in side %d of %s", i+1, sel)
		sideStart, err := validateNestedResult(plan, nested, word, n.Result, id, named)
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
// align or an all names it, as named says, and none where it is the side's
// value. It returns the ID its own sides start at.
func validateNestedResult(plan, nested, word string, result OutcomeID, id int, named bool) (int, error) {
	if !named {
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
// kind word, whose nodes start at sideID: it repeats the one slot of the node
// just before it, the side's only other node, over at least two types, each
// of which that slot fits. It returns the align's types.
func validateAlign(plan, sel, word string, i, sideID int, side []Node, a *Align, compatible func(target, outcome Type) bool) ([]Type, error) {
	source, err := validateNamedSource(plan, sel, word, "align", i, sideID, side, a.Result, a.Source, compatible)
	if err != nil {
		return nil, err
	}
	if len(source) != 1 {
		return nil, fmt.Errorf("plan %s: align %%t%d repeats %%t%d, which has %d slots", plan, a.Result, a.Source, len(source))
	}
	if len(a.Types) < 2 {
		return nil, fmt.Errorf("plan %s: align %%t%d has %d types, and repeats a slot over several", plan, a.Result, len(a.Types))
	}
	for _, t := range a.Types {
		if !compatible(t, source[0]) {
			return nil, fmt.Errorf("plan %s: align %%t%d of type %s does not fit %%t%d of type %s", plan, a.Result, typesString(a.Types), a.Source, source[0].String())
		}
	}
	return a.Types, nil
}

// validateAll checks an all that ends side i of a selection sel of the kind
// word, whose nodes start at sideID: it folds the slots of the node just
// before it, the side's only other node, which has several and can fail.
func validateAll(plan, sel, word string, i, sideID int, side []Node, all *All, compatible func(target, outcome Type) bool) error {
	source, err := validateNamedSource(plan, sel, word, "all", i, sideID, side, all.Result, all.Source, compatible)
	if err != nil {
		return err
	}
	if len(source) < 2 {
		return fmt.Errorf("plan %s: all %%t%d folds %%t%d, which has %d slot, already one bit", plan, all.Result, all.Source, len(source))
	}
	if !side[0].(Outcome).MayFail() {
		return fmt.Errorf("plan %s: all %%t%d folds %%t%d, which cannot fail, so the next after it would always run", plan, all.Result, all.Source)
	}
	return nil
}

// validateNamedSource checks the node that namer, an align or an all, names
// from the end of side i of a selection sel of the kind word, whose nodes
// start at sideID: the side holds that node and then namer, which binds id
// after the node's outcomes and names source, the node's own. It returns the
// node's slot types.
func validateNamedSource(plan, sel, word, namer string, i, sideID int, side []Node, id, source OutcomeID, compatible func(target, outcome Type) bool) ([]Type, error) {
	if len(side) != 2 {
		return nil, fmt.Errorf("plan %s: %s %%t%d ends side %d of %s, which holds %d nodes, and names the one node before it", plan, namer, id, i+1, sel, len(side))
	}
	types, err := validateSideNode(plan, sel, word, i, sideID, side[0], true, compatible)
	if err != nil {
		return nil, err
	}
	if bound, _ := result(side[0]); bound != source {
		return nil, fmt.Errorf("plan %s: %s %%t%d names %%t%d, and the node before it binds %%t%d", plan, namer, id, source, bound)
	}
	return types, validateDense(plan, namer, id, sideID+Outcomes(side[0]))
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
		if err := validateEval(p.Label, i, ev); err != nil {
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

// validateEval checks an eval whose outcome is i.
func validateEval(plan string, i int, ev *Eval) error {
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
	return validateAccesses(plan, node, ev.Expr, ev.Checked)
}

// validateSlots checks the slots of node, an eval or a check named as an
// error names it: each has a type, and names an owner exactly when borrowed.
func validateSlots(plan, node string, slots []Slot) error {
	for s, slot := range slots {
		if slot.Type == nil {
			return fmt.Errorf("plan %s: %s slot %d has no type", plan, node, s)
		}
		switch slot.Ownership {
		case Unmanaged, Owned:
			if slot.Owner != "" {
				return fmt.Errorf("plan %s: %s slot %d names owner %s but is not borrowed", plan, node, s, slot.Owner)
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

// validateAccesses checks plan §14.15: a node, an eval or a check, is marked
// checked exactly where it holds a checked access, so that every one runs
// under its node's guard. A literal cell resolves a failed access itself, a
// scope no plan node records.
func validateAccesses(plan, node string, expr ast.Expression, checked bool) error {
	outcome, cell := checkedAccesses(expr, false)
	if cell > 0 {
		return fmt.Errorf("plan %s: %s holds a checked access in a literal cell, a scope no plan node records", plan, node)
	}
	if outcome > 0 && !checked {
		return fmt.Errorf("plan %s: %s holds a checked access and is not marked checked", plan, node)
	}
	if outcome == 0 && checked {
		return fmt.Errorf("plan %s: %s is marked checked and holds no checked access", plan, node)
	}

	return nil
}

// checkedAccesses counts expr's checked accesses by the region that resolves
// a failed one (plan §9): the eval's outcome, or a literal cell around the
// access.
func checkedAccesses(expr ast.Expression, inCell bool) (outcome, cell int) {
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
		childOutcome, childCell := checkedAccesses(child, inCell)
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
// by the derived transfer.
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
			if src.node.MayFail() {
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
	for _, node := range p.Values() {
		if bound, binds := result(node); binds && bound == ref.Outcome {
			t, inRange := outcomeSlotType(node, ref.Slot)
			if !inRange {
				return nil, fmt.Errorf("plan %s: commit references %%t%d slot %d out of range", p.Label, ref.Outcome, ref.Slot)
			}
			return t, nil
		}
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
