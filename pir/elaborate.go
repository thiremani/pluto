package pir

import (
	"cmp"
	"slices"
)

// Elaborate derives each mapping's transfers and the statement's releases
// (plan §6, §8) from the plan's own annotations, trusting the shape the
// compiler builds; Validate re-checks them.
// The first mapping in commit order takes a replaced owner's value and later
// borrows of it copy, so one source feeding several targets is never moved
// twice. An unmanaged input is copied into a TypeOwnsHeap target; owned and
// borrowed inputs move, copy, or transfer regardless of it. Replacement
// and promotion follow HoldsHeap.
func Elaborate(p *AssignPlan) {
	// A borrow takes its owner's old value only when neither its own mapping
	// nor the owner's replacement may skip: were one to land without the
	// other, two bindings would hold one value, or none. A gate is no such
	// skip, since it rejects both together.
	replaced := make(map[string]bool, len(p.Commit))
	takeable := make(map[string]bool, len(p.Commit))
	for _, m := range p.Commit {
		if m.Target.binds() && m.Target.HoldsHeap {
			replaced[m.Target.Name] = true
			takeable[m.Target.Name] = !p.maySkip(m)
		}
	}

	taken := make(map[string]bool)
	partial := p.partialNeeds()
	var releases Releases
	for i := range p.Commit {
		m := &p.Commit[i]
		sources := p.sources(m.Outcome)
		m.Transfers = make([]Transfer, len(sources))
		for j, src := range sources {
			owned := src.slot().Ownership == Owned
			if m.Target.Kind == DiscardTarget {
				if owned {
					releases.Discarded = append(releases.Discarded, src.ref)
				}
				continue
			}

			// Nor does a borrow take anything where its own mapping may skip,
			// or where it is one side of a first, which supplies the value on
			// one path only.
			mayTake := takeable
			if len(sources) > 1 || p.maySkip(*m) {
				mayTake = nil
			}
			if _, isCheck := src.node.(*Check); owned && isCheck {
				releases.Skipped = append(releases.Skipped, src.ref)
			}
			if unneeded(src, partial) {
				releases.Unneeded = append(releases.Unneeded, src.ref)
			}
			m.Transfers[j] = bindingTransfer(src.slot(), m.Target, mayTake, taken)
		}
	}
	// The lowering frees discards source by source, each one's slots in order.
	slices.SortFunc(releases.Discarded, compareRefs)

	for _, m := range p.Commit {
		if replaced[m.Target.Name] && !taken[m.Target.Name] {
			releases.Replaced = append(releases.Replaced, m.Target.Name)
		}
	}

	// A node that is only tested hands its outcome to nothing, so what it
	// built is released.
	for _, sup := range p.tests() {
		id, _ := result(sup)
		for i, slot := range sup.slots() {
			if slot.Ownership == Owned {
				releases.Tested = append(releases.Tested, OutcomeRef{Outcome: id, Slot: i})
			}
		}
	}
	releases.Read, releases.Exit = p.selectionReleases()
	p.Releases = releases
}

// compareRefs orders refs by outcome, then slot.
func compareRefs(a, b OutcomeRef) int {
	return cmp.Or(cmp.Compare(a.Outcome, b.Outcome), cmp.Compare(a.Slot, b.Slot))
}

// bindingTransfer picks how a binding acquires its outcome; takeable holds
// the owners whose old value a borrow may take. An element borrow copies,
// since its owner's old value is the whole array.
func bindingTransfer(slot Slot, target Target, takeable, taken map[string]bool) Transfer {
	switch slot.Ownership {
	case Owned:
		return Move
	case Borrowed:
		if slot.Whole && takeable[slot.Owner] && !taken[slot.Owner] {
			taken[slot.Owner] = true
			return Move
		}
		return Copy
	}
	if target.TypeOwnsHeap {
		return Copy
	}
	return Store
}
