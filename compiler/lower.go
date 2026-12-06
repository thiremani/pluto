package compiler

import (
	"fmt"
	"slices"

	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/pir"
	"tinygo.org/x/go-llvm"
)

// slotMask is a per-slot boolean mask of a fixed width: a context's need, a
// node's yielded slots, or the slots a node built. A nil bits slice means
// every slot is set (every slot needed, every slot that ran yielded, or every
// slot built). Every width mismatch panics immediately; transitions between a
// repeated scalar (width 1) and a multi-slot consumer go through explicit
// helpers (anyOf, spreadScalarYield, operandNeed).
type slotMask struct {
	width int
	bits  []llvm.Value
}

// allSlots returns a mask of width slots with every slot unconditionally set.
func allSlots(width int) slotMask {
	if width <= 0 {
		panic(fmt.Sprintf("internal: invalid slot mask width %d", width))
	}
	return slotMask{width: width}
}

// newSlotMask wraps per-slot bits as a slotMask, canonicalizing an all-nil
// slice to allSlots so isAll is an exact O(1) check.
func newSlotMask(bits []llvm.Value) slotMask {
	if len(bits) == 0 {
		panic("internal: empty slot mask")
	}
	for _, bit := range bits {
		if !bit.IsNil() {
			return slotMask{width: len(bits), bits: bits}
		}
	}
	return slotMask{width: len(bits)}
}

// singleSlotMask returns a width-1 mask for bit (allSlots(1) when bit is nil).
func singleSlotMask(bit llvm.Value) slotMask {
	if bit.IsNil() {
		return allSlots(1)
	}
	return slotMask{width: 1, bits: []llvm.Value{bit}}
}

// repeatBit returns a width-slot mask where every slot carries bit.
func repeatBit(bit llvm.Value, width int) slotMask {
	if width <= 0 {
		panic(fmt.Sprintf("internal: invalid slot mask width %d", width))
	}
	if bit.IsNil() {
		return slotMask{width: width}
	}
	bits := make([]llvm.Value, width)
	for i := range bits {
		bits[i] = bit
	}
	return slotMask{width: width, bits: bits}
}

// isAll reports a mask whose every slot is unconditionally set.
func (m slotMask) isAll() bool {
	return m.bits == nil
}

// checkWidth panics when m's width does not match width.
func (m slotMask) checkWidth(width int) {
	if m.width != width {
		panic(fmt.Sprintf("internal: slot mask width %d does not match %d", m.width, width))
	}
}

// at returns slot i's bit (nil when unconditionally set).
func (m slotMask) at(i int) llvm.Value {
	if i < 0 || i >= m.width {
		panic(fmt.Sprintf("internal: slot index %d out of range for width %d", i, m.width))
	}
	if m.bits == nil {
		return llvm.Value{}
	}
	return m.bits[i]
}

// uniformBit reports whether every slot of m carries the exact same bit value
// (nil when every slot is unconditionally set).
func (m slotMask) uniformBit() (llvm.Value, bool) {
	if m.width <= 0 {
		panic(fmt.Sprintf("internal: invalid slot mask width %d", m.width))
	}
	if m.bits == nil {
		return llvm.Value{}, true
	}
	first := m.bits[0]
	for _, bit := range m.bits[1:] {
		if bit != first {
			return llvm.Value{}, false
		}
	}
	return first, true
}

// sharedBit reports whether every slot index in slots carries the exact same
// bit value in m.
func (m slotMask) sharedBit(slots []int) (llvm.Value, bool) {
	first := m.at(slots[0])
	for _, slot := range slots[1:] {
		if m.at(slot) != first {
			return llvm.Value{}, false
		}
	}
	return first, true
}

// loweredValue is a node's result: its slot values paired with the width-typed
// mask of slots that yielded. A missing yield mask (yielded.isAll()) means
// every slot that ran yielded; ran stays separate on loweredSource.
type loweredValue struct {
	out     []*Symbol
	yielded slotMask
}

// loweredSource is one eval or check that can supply a node's outcome, or the
// node an align repeats, taken whole, after it ran: its slots, in memory where
// it ran on a path of its own, and masks. ran: the node ran, nil where it ran
// unconditionally on its path. slotRan: each slot's work ran (allSlots where
// every slot ran with the node). built: each slot was constructed by the node
// (all slots share ran for a multi-output call; per-slot slotRan for a
// slotwise operator). yielded: each slot yielded the outcome, width matching
// the selection it feeds. transfer: which of a mapping's transfers its value
// takes, those of the plan's suppliers before it counted. An align's suppliers
// take one: none is owned or takes over its owner's value, and the validator
// holds a mapping's sources to storing or none storing.
type loweredSource struct {
	id       pir.OutcomeID
	out      []*Symbol
	ran      llvm.Value
	slotRan  slotMask
	built    slotMask
	yielded  slotMask
	transfer int
}

// ranAt is the bit that says slot i of the selection src supplies ran: its
// own bit where its node's need was per slot, and otherwise the node's.
func (src loweredSource) ranAt(i int) llvm.Value {
	if !src.slotRan.isAll() {
		return src.slotRan.at(i)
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

	admitted := c.foldMask(c.lowerTested(cond, allSlots(pir.SlotCount(cond)), plan.Tested))
	fresh := c.backBranchedTargets(plan)
	c.withCondBranch(admitted, "gate", func() {
		nodes := c.lowerValues(plan)
		c.nameFreshTargets(fresh, replaced)
		c.commitValues(plan, nodes, replaced)
	}, nil)
}

// lowerTested runs a node only tested, a gate's condition or a side before a
// last's final one, under need (whose width must match node's slots), and
// returns the mask of slots that yielded, already narrowed to need. Each eval
// or check releases what it built where it built it. A first or a last runs
// its sides on paths of their own, so its bits sit in memory, cleared before.
func (c *Compiler) lowerTested(node pir.Node, need slotMask, tested []pir.OutcomeRef) slotMask {
	need.checkWidth(pir.SlotCount(node))

	switch n := node.(type) {
	case *pir.First:
		yielded := c.clearedFlags("first_tested.mem", len(n.Types))
		c.lowerTestedFirst(n.Sides, need, tested, yielded)
		return c.loadMask(yielded, len(n.Types), "first_tested")
	case *pir.Last:
		yielded := c.clearedFlags("last_yielded.mem", len(n.Types))
		c.lowerTestedLast(n.Sides, need, tested, yielded)
		return c.loadMask(yielded, len(n.Types), "last_yielded")
	}

	src := c.lowerSource(node.(pir.Supplier), need)
	c.dropBuiltSlots(tested, src, "check_free")
	if _, isEval := node.(*pir.Eval); isEval {
		return c.narrowMask(need, src.yielded)
	}
	return src.yielded
}

// lowerTestedSide runs a side that is only tested under need and returns a
// mask of need's width saying which requested slots yielded: an align repeats
// a one-slot node entered whole and spreads its yield only to requesting
// slots, an all runs its multi-slot node whole and folds all slots into one
// bit gating need, and a one-slot side in a multi-slot last runs whole and
// spreads its yield to need.
func (c *Compiler) lowerTestedSide(side []pir.Node, need slotMask, tested []pir.OutcomeRef) slotMask {
	switch n := side[len(side)-1].(type) {
	case *pir.Align:
		need.checkWidth(len(n.Types))
		own := c.lowerTested(side[len(side)-2], allSlots(1), tested)
		return c.spreadScalarYield(need, own, "align_yielded")
	case *pir.All:
		child := side[len(side)-2]
		own := singleSlotMask(c.foldMask(c.lowerTested(child, allSlots(pir.SlotCount(child)), tested)))
		return c.spreadScalarYield(need, own, "all_yielded")
	}
	val := side[len(side)-1]
	if pir.SlotCount(val) == 1 && need.width > 1 {
		own := c.lowerTested(val, allSlots(1), tested)
		return c.spreadScalarYield(need, own, "need")
	}
	return c.lowerTested(val, need, tested)
}

// lowerTestedFirst runs the first of sides under need into yielded and, for
// the needed slots it left empty, the sides after it.
func (c *Compiler) lowerTestedFirst(sides [][]pir.Node, need slotMask, tested []pir.OutcomeRef, yielded []llvm.Value) {
	held := c.lowerTestedSide(sides[0], need, tested)
	c.storeYields(yielded, need, held)
	if len(sides) == 1 {
		return
	}

	missing := c.narrowMask(need, c.notMask(held, "first_failed"))
	c.withNeed(missing, "first_fallback", func(inner slotMask) {
		c.lowerTestedFirst(sides[1:], inner, tested, yielded)
	})
}

// lowerTestedLast runs the first of sides under need and, for the needed
// slots it yielded, the sides after it; the final side sets yielded.
func (c *Compiler) lowerTestedLast(sides [][]pir.Node, need slotMask, tested []pir.OutcomeRef, yielded []llvm.Value) {
	held := c.lowerTestedSide(sides[0], need, tested)
	if len(sides) == 1 {
		c.storeYields(yielded, need, held)
		return
	}

	c.withNeed(held, "last_next", func(inner slotMask) {
		c.lowerTestedLast(sides[1:], inner, tested, yielded)
	})
}

// anyOf converts a consumer need mask into a width-1 need ("any consumer slot
// needs the repeated scalar").
func (c *Compiler) anyOf(need slotMask) slotMask {
	if bit, uniform := need.uniformBit(); uniform {
		return singleSlotMask(bit)
	}
	return singleSlotMask(c.orSlotConds(need.bits, "need_any"))
}

// spreadScalarYield applies a width-1 yield mask only to the consumer slots
// requested by need, returning a mask of need's width.
func (c *Compiler) spreadScalarYield(need, scalar slotMask, name string) slotMask {
	scalar.checkWidth(1)
	return c.andMaskWithBit(need, scalar.at(0), name)
}

// narrowMask ANDs two masks of identical width slot by slot.
func (c *Compiler) narrowMask(need, held slotMask) slotMask {
	held.checkWidth(need.width)
	if need.isAll() {
		return held
	}
	if held.isAll() {
		return need
	}
	out := make([]llvm.Value, need.width)
	for i := range out {
		out[i] = c.andConds(need.at(i), held.at(i), fmt.Sprintf("need_%d", i))
	}
	return newSlotMask(out)
}

// notMask negates each slot of m, preserving its width.
func (c *Compiler) notMask(m slotMask, name string) slotMask {
	if bit, uniform := m.uniformBit(); uniform {
		if bit.IsNil() {
			return repeatBit(llvm.ConstInt(c.mapToLLVMType(Int{Width: 1}), 0, false), m.width)
		}
		return repeatBit(c.builder.CreateNot(bit, name), m.width)
	}
	negated := make([]llvm.Value, m.width)
	for i := range negated {
		bit := m.at(i)
		if bit.IsNil() {
			negated[i] = llvm.ConstInt(c.mapToLLVMType(Int{Width: 1}), 0, false)
			continue
		}
		negated[i] = c.builder.CreateNot(bit, name)
	}
	return newSlotMask(negated)
}

// orMasks ORs two masks of identical width slot by slot (nil means true).
func (c *Compiler) orMasks(a, b slotMask, name string) slotMask {
	b.checkWidth(a.width)
	if a.isAll() || b.isAll() {
		return allSlots(a.width)
	}
	out := make([]llvm.Value, a.width)
	for i := range out {
		av, bv := a.at(i), b.at(i)
		if av.IsNil() || bv.IsNil() {
			continue
		}
		out[i] = c.builder.CreateOr(av, bv, name)
	}
	return newSlotMask(out)
}

// foldMask ANDs every slot of m into one bit (nil when every slot is set).
func (c *Compiler) foldMask(m slotMask) llvm.Value {
	if bit, uniform := m.uniformBit(); uniform {
		return bit
	}
	return c.foldSlotConds(m.bits)
}

// andMaskWithBit ANDs every slot of m with one scalar bit, preserving m's width.
func (c *Compiler) andMaskWithBit(m slotMask, bit llvm.Value, name string) slotMask {
	if bit.IsNil() {
		return m
	}
	if b, uniform := m.uniformBit(); uniform {
		return repeatBit(c.andConds(b, bit, name), m.width)
	}
	out := make([]llvm.Value, m.width)
	for i := range out {
		out[i] = c.andConds(m.at(i), bit, name)
	}
	return newSlotMask(out)
}

// operandNeed converts a parent operator's or comparison's need to operand's
// width: identical when widths match, and allSlots(1) when a single-slot
// operand is repeated into several slots (the parent runs only where some
// consumer slot is needed, so the scalar is needed whole once entered).
func (c *Compiler) operandNeed(operand ast.Expression, parentNeed slotMask) slotMask {
	width := len(c.ExprCache[key(c.FuncNameMangled, operand)].OutTypes)
	if width == parentNeed.width {
		return parentNeed
	}
	if width == 1 {
		return allSlots(1)
	}
	panic(fmt.Sprintf("internal: operand width %d does not fit parent width %d", width, parentNeed.width))
}

// withNeed runs body where some slot need names is needed, handing it the
// need of the same width that body runs under: when every slot of need shares
// one bit, that bit is the branch itself, so every slot is needed inside body.
func (c *Compiler) withNeed(need slotMask, name string, body func(slotMask)) {
	if bit, uniform := need.uniformBit(); uniform {
		c.withCondBranch(bit, name, func() { body(allSlots(need.width)) }, nil)
		return
	}
	c.withCondBranch(c.orSlotConds(need.bits, "need_any"), name, func() { body(need) }, nil)
}

// storeYields records in flags the slots a side yielded (held is already
// narrowed to need). Where need is allSlots every slot was empty before the
// side ran, so the bits are stored directly; otherwise they join what earlier
// sides set.
func (c *Compiler) storeYields(flags []llvm.Value, need, held slotMask) {
	need.checkWidth(len(flags))
	held.checkWidth(len(flags))
	i1 := Int{Width: 1}
	for i, flag := range flags {
		bit := c.trueIfNil(held.at(i))
		if !need.isAll() {
			before := c.createLoad(flag, i1, "yielded_before")
			bit = c.builder.CreateOr(before, bit, "yielded_now")
		}
		c.createStore(bit, flag, i1)
	}
}

// lowerValues runs the nodes whose outcomes the commit maps.
func (c *Compiler) lowerValues(plan *pir.AssignPlan) []loweredNode {
	var nodes []loweredNode
	for _, node := range plan.Values() {
		switch n := node.(type) {
		case pir.Supplier:
			src := c.lowerSource(n, allSlots(pir.SlotCount(n)))
			nodes = append(nodes, loweredNode{id: src.id, sources: []loweredSource{src}, groups: landingGroups(n)})
		case *pir.First:
			nodes = append(nodes, c.lowerSelection(n.Result, n, firstFlags, plan.Tested))
		case *pir.Last:
			nodes = append(nodes, c.lowerSelection(n.Result, n, lastFlags, plan.Tested))
		}
	}
	return nodes
}

// lowerSource runs an eval or a check under need (width matching sup's slots)
// and returns its outcome with the masks saying which slots ran, were built,
// and yielded.
func (c *Compiler) lowerSource(sup pir.Supplier, need slotMask) loweredSource {
	n := pir.SlotCount(sup)
	need.checkWidth(n)
	built := need
	if pir.BuildsTogether(sup) {
		built = allSlots(n)
	}
	src := loweredSource{slotRan: need, built: built}
	if check, isCheck := sup.(*pir.Check); isCheck {
		res := c.lowerCheck(check, need)
		src.id, src.out, src.yielded = check.Result, res.out, res.yielded
		return src
	}

	ev := sup.(*pir.Eval)
	res := c.lowerEval(ev, need)
	src.id, src.out, src.yielded = ev.Result, res.out, res.yielded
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

// lowerCheck compares a check's operands, under need (width matching ch's
// slots), once its selections ran. It returns the left operand, which is the
// check's outcome, and the mask of slots that yielded. A read past the end in
// its own operands gives a zero the comparison still computes with, and clears
// every slot.
func (c *Compiler) lowerCheck(ch *pir.Check, need slotMask) loweredValue {
	need.checkWidth(len(ch.Slots))
	selectionValues, need := c.lowerCheckSelections(ch, need)
	if !ch.Checked {
		return c.compareSlots(ch, need, selectionValues)
	}

	guard := c.pushBoundsGuard("check_bounds_guard")
	defer c.popBoundsGuard()

	res := c.compareSlots(ch, need, selectionValues)
	inBounds := c.createLoad(guard, Int{Width: 1}, "check_bounds_ok")
	res.yielded = c.andMaskWithBit(res.yielded, inBounds, "check_yielded")
	return res
}

// lowerCheckSelections runs a check's selections, in source order, each for
// the slots its context needs that those before it yielded, and returns their
// values by the operand subtree each computes, nil for a check with no
// selections, and the need the check's own work runs under: the slots every
// one of them yielded.
func (c *Compiler) lowerCheckSelections(ch *pir.Check, need slotMask) (map[ast.Expression][]*Symbol, slotMask) {
	if len(ch.Selections) == 0 {
		return nil, need
	}

	plan := c.currentStmtCtx().plan
	selectionValues := make(map[ast.Expression][]*Symbol, len(ch.Selections))
	for _, sel := range ch.Selections {
		selNode := plan.Find(sel.Outcome)
		selNeed := need
		if pir.SlotCount(selNode) == 1 && need.width > 1 {
			selNeed = c.anyOf(need)
		}
		res := c.lowerWhole(selNode, selNeed, plan.Tested)
		selectionValues[sel.Expr] = res.out
		if res.yielded.width == 1 && need.width > 1 {
			need = c.spreadScalarYield(need, res.yielded, "need")
		} else {
			need = c.narrowMask(need, res.yielded)
		}
	}
	return selectionValues, need
}

// wholeFlags names the flags of the sources of a node taken whole.
var wholeFlags = flagNames{ran: "whole_ran", yielded: "whole_yielded"}

// lowerWhole runs a node taken as one value, a check's selection or a node an
// align repeats, where some slot need names is needed (need's width must match
// node's slots), and returns its value, each slot taking the first source that
// yielded it, and the mask of slots that yielded (allSlots where every needed
// slot did). Its flags are cleared before it runs, so they read false where it
// did not.
func (c *Compiler) lowerWhole(node pir.Node, need slotMask, tested []pir.OutcomeRef) loweredValue {
	n := pir.SlotCount(node)
	need.checkWidth(n)
	flags := c.appendSideFlags(nil, node, false, n, wholeFlags)
	sources := make([]loweredSource, len(flags))
	c.withNeed(need, "whole", func(inner slotMask) {
		c.lowerSupplying(node, inner, tested, "", sources, flags)
	})
	c.loadSources(sources, flags, n, wholeFlags)
	values := c.selectedValues(sources, n)
	if !node.(pir.Outcome).MayFail() {
		return loweredValue{out: values, yielded: allSlots(n)}
	}
	return loweredValue{out: values, yielded: c.wholeYields(sources, n)}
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
			value = c.builder.CreateSelect(sources[s].yielded.at(i), other, value, "whole_select")
		}
		values[i] = &Symbol{Val: value, Type: last.Type}
	}
	return values
}

// wholeYields is the mask that says which of n slots some of sources yielded,
// as groupYielded gives a group's, for a node taken whole that can fail.
func (c *Compiler) wholeYields(sources []loweredSource, n int) slotMask {
	yielded := make([]llvm.Value, n)
	for i := range yielded {
		yielded[i] = c.groupYielded(loweredNode{sources: sources}, []int{i})
	}
	return newSlotMask(yielded)
}

// compareSlots compares a check's operands slot by slot: whole where every
// slot is needed and it has no selections, and otherwise only the needed
// slots, reading each selection's value where its operand spells it.
func (c *Compiler) compareSlots(ch *pir.Check, need slotMask, selectionValues map[ast.Expression][]*Symbol) loweredValue {
	need.checkWidth(len(ch.Slots))
	if selectionValues != nil {
		return c.compareWithSelections(ch, need, selectionValues)
	}
	if need.isAll() {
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
func (c *Compiler) compareWithSelections(ch *pir.Check, need slotMask, selectionValues map[ast.Expression][]*Symbol) loweredValue {
	need.checkWidth(len(ch.Slots))
	held := c.clearedFlags("check_held.mem", len(ch.Slots))
	var staged []*Symbol
	c.withNeed(need, "check_selections", func(inner slotMask) {
		staged = c.stageSelectionCompare(ch, inner, selectionValues, held)
	})
	return loweredValue{out: c.derefSlots(staged), yielded: c.loadMask(held, len(ch.Slots), "check_held")}
}

// stageSelectionCompare compares a check's operands under need, as
// slotwiseCheck does, storing in held whether each slot held, and stages each
// slot of the left operand in memory.
func (c *Compiler) stageSelectionCompare(ch *pir.Check, need slotMask, selectionValues map[ast.Expression][]*Symbol, held []llvm.Value) []*Symbol {
	need.checkWidth(len(ch.Slots))
	left, right, rightIsLeaf := c.slotwiseOperands(ch.Expr, need, selectionValues)
	c.compareEach(ch.Expr, need, left, right, rightIsLeaf, held)

	out := make([]*Symbol, len(ch.Slots))
	for i := range out {
		out[i] = slotAt(left, i)
	}
	return c.stageSlots(out, "check_left.mem")
}

// compareOperands evaluates a comparison of n slots: its left operand and the
// mask that says whether the comparison holds for each slot. The right operand
// is only compared, so it is released here.
func (c *Compiler) compareOperands(cmp *ast.InfixExpression, n int) loweredValue {
	left := c.compileExpression(cmp.Left, nil)
	right := c.compileExpression(cmp.Right, nil)
	out := make([]*Symbol, n)
	held := make([]llvm.Value, n)
	for i := range n {
		out[i], held[i] = c.compareScalars(cmp.Operator, slotAt(left, i), slotAt(right, i))
	}
	c.freeTemporary(cmp.Right, right)
	return loweredValue{out: out, yielded: newSlotMask(held)}
}

// lowerEval compiles one eval under need (width matching ev's slots) and
// returns its outcome with the mask of slots that yielded (allSlots for an
// eval that always yields). A checked eval runs under a bounds guard of its
// own, which each of its index reads ANDs its in-bounds bit into (plan §9). A
// read past the end gives a zero later operators still compute with, and a
// call after it does not run.
func (c *Compiler) lowerEval(ev *pir.Eval, need slotMask) loweredValue {
	n := len(ev.Slots)
	need.checkWidth(n)
	if !ev.Checked {
		return loweredValue{out: c.evalSlots(ev, need), yielded: allSlots(n)}
	}

	guard := c.pushBoundsGuard("assign_bounds_guard")
	defer c.popBoundsGuard()

	out := c.evalSlots(ev, need)
	ok := c.createLoad(guard, Int{Width: 1}, "assign_bounds_ok")
	return loweredValue{out: out, yielded: repeatBit(ok, n)}
}

// evalSlots compiles an eval whole where every slot is needed, and otherwise
// only its needed slots.
func (c *Compiler) evalSlots(ev *pir.Eval, need slotMask) []*Symbol {
	need.checkWidth(len(ev.Slots))
	if need.isAll() {
		return c.compileExpression(ev.Expr, nil)
	}
	return c.slotwiseEval(ev, need)
}

// slotwiseEval compiles an eval of several slots where only those need names
// are needed (plan §4), the counterpart of legacy's per-slot spine. An eval
// whose slots come from a call is that call's outcome.
func (c *Compiler) slotwiseEval(ev *pir.Eval, need slotMask) []*Symbol {
	out, _ := c.slotwiseValue(ev.Expr, need, nil)
	return out
}

// slotwiseValue compiles expr under need (whose width must match expr's slot
// count) in evaluation order and returns its value per slot, and whether expr
// is a leaf: a node of no operator or of one slot, which runs whole wherever
// some slot is needed, every slot it feeds reading its one value, or one of a
// check's selections, whose value its node gives. What a leaf operand built is
// released once, after the work that reads it. An operator over several slots
// or holding a selection compiles its operands first (converting width
// explicitly via operandNeed), then each needed slot's work on that slot's own
// path, staged in memory, so a needed slot's zero divisor stops before a later
// read clears the guard.
func (c *Compiler) slotwiseValue(expr ast.Expression, need slotMask, selectionValues map[ast.Expression][]*Symbol) ([]*Symbol, bool) {
	types := c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes
	need.checkWidth(len(types))
	if values, isSelection := selectionValues[expr]; isSelection {
		return values, true
	}
	op, isOperation := expr.(ast.Operation)
	whole := len(types) == 1
	if !isOperation || whole && !holdsSelection(op, selectionValues) {
		return c.compileExpression(expr, nil), true
	}

	operands := op.Operands()
	values := make([][]*Symbol, len(operands))
	leaves := make([]bool, len(operands))
	for j, operand := range operands {
		values[j], leaves[j] = c.slotwiseValue(operand, c.operandNeed(operand, need), selectionValues)
	}

	mems := make([]llvm.Value, len(types))
	for i, t := range types {
		mems[i] = c.createEntryBlockAlloca(c.mapToLLVMType(t), "slot_value.mem")
		c.withCondBranch(need.at(i), "slot_need", func() {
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
	return out, whole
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
// operand slot by slot, and the mask of slots that held; a slot no one needed
// holds neither.
func (c *Compiler) slotwiseCheck(ch *pir.Check, need slotMask) loweredValue {
	need.checkWidth(len(ch.Slots))
	left, right, rightIsLeaf := c.slotwiseOperands(ch.Expr, need, nil)
	held := c.clearedFlags("check_held.mem", len(ch.Slots))
	c.compareEach(ch.Expr, need, left, right, rightIsLeaf, held)
	return loweredValue{out: left, yielded: c.loadMask(held, len(ch.Slots), "check_held")}
}

// slotwiseOperands compiles a comparison's operands under need, converting
// each operand's width explicitly via operandNeed, and returns them and
// whether the right one is a leaf. A left operand that is a leaf is read
// where the check ran.
func (c *Compiler) slotwiseOperands(cmp *ast.InfixExpression, need slotMask, selectionValues map[ast.Expression][]*Symbol) ([]*Symbol, []*Symbol, bool) {
	left, leftIsLeaf := c.slotwiseValue(cmp.Left, c.operandNeed(cmp.Left, need), selectionValues)
	if leftIsLeaf {
		left = c.derefSlots(left)
	}
	right, rightIsLeaf := c.slotwiseValue(cmp.Right, c.operandNeed(cmp.Right, need), selectionValues)
	return left, right, rightIsLeaf
}

// compareEach compares each slot need names of a comparison's operands and
// stores whether it holds in held. The right operand is only compared, so it
// is released here.
func (c *Compiler) compareEach(cmp *ast.InfixExpression, need slotMask, left, right []*Symbol, rightIsLeaf bool, held []llvm.Value) {
	need.checkWidth(len(held))
	for i := range held {
		c.withCondBranch(need.at(i), "slot_need", func() {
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
	c.lowerSupplying(node, allSlots(n), tested, "", sources, flags)
	c.loadSources(sources, flags, n, names)
	return loweredNode{id: id, sources: sources, groups: landingGroups(node)}
}

// loadSources reads into sources the flags a selection of n slots set for
// them, once it ran: where each ran, which slots it built (derived from ran
// for multi-output calls and from slotRan for slotwise operators), and which
// slots it yielded, through the align it sits behind.
func (c *Compiler) loadSources(sources []loweredSource, flags []sideFlags, n int, names flagNames) {
	i1 := Int{Width: 1}
	transfer := 0
	for i := range sources {
		sources[i].transfer = transfer
		transfer += flags[i].supplies
		if !flags[i].ran.IsNil() {
			sources[i].ran = c.createLoad(flags[i].ran, i1, names.ran)
		}
		if flags[i].align != nil {
			sources[i].slotRan = allSlots(1)
			// An aligned side allocates no ran flag, so built cannot distinguish
			// a skipped side after branches rejoin. Safe today because the router
			// rejects repeated owned suppliers (planSideEligible); lifting that
			// restriction requires tracking whether the aligned supplier ran.
			sources[i].built = allSlots(1)
			sources[i].yielded = c.loadSourceYield(flags[i], n, names.yielded)
			continue
		}
		sources[i].slotRan = c.loadMask(flags[i].slotRan, n, names.ran+"_slot")
		if !sources[i].ran.IsNil() {
			sources[i].built = repeatBit(sources[i].ran, n)
		} else {
			sources[i].built = sources[i].slotRan
		}
		sources[i].yielded = c.loadSourceYield(flags[i], n, names.yielded)
	}
}

// loadSourceYield loads a source's yield mask of width n from flags: an
// aligned scalar's width-1 yield spreads only to the consumer slots recorded
// in flags.align, and any other source loads its own width-n yield directly.
func (c *Compiler) loadSourceYield(flags sideFlags, n int, name string) slotMask {
	if flags.align == nil {
		return c.loadMask(flags.yielded, n, name)
	}
	needed := c.loadMask(flags.align, n, "align_needed")
	own := c.loadMask(flags.yielded, 1, name)
	return c.spreadScalarYield(needed, own, "align_yielded")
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
		var ran llvm.Value
		if pir.BuildsTogether(node.(pir.Supplier)) {
			ran = c.clearedFlag(names.ran + ".mem")
		}
		return append(flags, sideFlags{
			ran:      ran,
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

// lowerSupplying runs node, whose value a mapping takes, under need (whose
// width must match node's slots) into sources and flags, which hold its
// sources in the order they run. A source stages its value in memory named
// slot, which the commit reads where it yielded; a first or a last names its
// own sides'.
func (c *Compiler) lowerSupplying(node pir.Node, need slotMask, tested []pir.OutcomeRef, slot string, sources []loweredSource, flags []sideFlags) {
	need.checkWidth(pir.SlotCount(node))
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
// node. The node an align repeats has one slot, so it is entered whole and
// taken as one value, staged in memory named slot, which its own sources chose
// where they ran; the align records need and spreads the scalar's yield only
// to the requesting slots.
func (c *Compiler) lowerSide(side []pir.Node, need slotMask, tested []pir.OutcomeRef, slot string, sources []loweredSource, flags []sideFlags) {
	align, isAlign := side[len(side)-1].(*pir.Align)
	if !isAlign {
		c.lowerSupplying(side[len(side)-1], need, tested, slot, sources, flags)
		return
	}

	need.checkWidth(len(align.Types))
	c.storeMask(flags[0].align, need)
	res := c.lowerWhole(side[len(side)-2], allSlots(1), tested)
	sources[0] = loweredSource{
		id:      align.Source,
		out:     c.stageSlots(res.out, slot),
		slotRan: allSlots(1),
		built:   allSlots(1),
		yielded: c.spreadScalarYield(need, res.yielded, "align_yielded"),
	}
	if flags[0].yielded != nil {
		c.createStore(res.yielded.at(0), flags[0].yielded[0], Int{Width: 1})
	}
}

// storeMask records m in flags, one bit per slot.
func (c *Compiler) storeMask(flags []llvm.Value, m slotMask) {
	m.checkWidth(len(flags))
	i1 := Int{Width: 1}
	for i, flag := range flags {
		c.createStore(c.trueIfNil(m.at(i)), flag, i1)
	}
}

// lowerSides runs the first of a first's sides under need and, for the needed
// slots it left empty, the sides after it.
func (c *Compiler) lowerSides(sides [][]pir.Node, need slotMask, tested []pir.OutcomeRef, sources []loweredSource, flags []sideFlags) {
	k := sideSourceCount(sides[0])
	c.lowerSide(sides[0], need, tested, "first_side.mem", sources[:k], flags[:k])
	if len(sides) == 1 {
		return
	}

	failed := c.notMask(c.sideYielded(sides[0], sources[:k], flags[:k]), "first_failed")
	c.withNeed(c.narrowMask(need, failed), "first_fallback", func(inner slotMask) {
		c.lowerSides(sides[1:], inner, tested, sources[k:], flags[k:])
	})
}

// sideYielded is the mask that says which slots the side of a first that just
// ran yielded: an eval's, check's or align's own, and for a last, whose
// sources ran on paths of their own, whether the flag of any of them is set,
// as the last's slots see it.
func (c *Compiler) sideYielded(side []pir.Node, sources []loweredSource, flags []sideFlags) slotMask {
	last, isLast := side[len(side)-1].(*pir.Last)
	if !isLast {
		return sources[0].yielded
	}

	n := len(last.Types)
	yielded := c.loadSourceYield(flags[0], n, "last_yielded")
	for _, own := range flags[1:] {
		yielded = c.orMasks(yielded, c.loadSourceYield(own, n, "last_yielded"), "last_any_yielded")
	}
	return yielded
}

// lowerLastSides runs the first of a last's sides under need and, for the
// needed slots it yielded, the sides after it (plan §4). A side before the
// final one is only tested, and the final one supplies the last's value.
func (c *Compiler) lowerLastSides(sides [][]pir.Node, need slotMask, tested []pir.OutcomeRef, sources []loweredSource, flags []sideFlags) {
	if len(sides) == 1 {
		c.lowerSide(sides[0], need, tested, "last_side.mem", sources, flags)
		return
	}

	held := c.lowerTestedSide(sides[0], need, tested)
	c.withNeed(held, "last_next", func(inner slotMask) {
		c.lowerLastSides(sides[1:], inner, tested, sources, flags)
	})
}

// lowerStaged runs an eval or a check inside a first or a last under need,
// stages its value in memory named slot, and sets the flags it has: that it
// ran, that each slot did where need held, and whether each slot yielded,
// which only a needed one can.
func (c *Compiler) lowerStaged(sup pir.Supplier, need slotMask, slot string, flags sideFlags) loweredSource {
	i1 := Int{Width: 1}
	src := c.lowerSource(sup, need)
	src.out = c.stageSlots(src.out, slot)

	if !flags.ran.IsNil() {
		c.createStore(llvm.ConstInt(c.mapToLLVMType(i1), 1, false), flags.ran, i1)
	}
	if flags.slotRan == nil {
		if !src.yielded.isAll() {
			c.createStore(src.yielded.at(0), flags.yielded[0], i1)
		}
		return src
	}

	c.storeMask(flags.slotRan, need)
	c.storeMask(flags.yielded, c.narrowMask(need, src.yielded))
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

// loadMask reads each flag into a width-checked slotMask, returning allSlots
// when flags is nil.
func (c *Compiler) loadMask(flags []llvm.Value, width int, name string) slotMask {
	if flags == nil {
		return allSlots(width)
	}
	if len(flags) != width {
		panic(fmt.Sprintf("internal: flag count %d does not match width %d", len(flags), width))
	}
	bits := make([]llvm.Value, width)
	for i, flag := range flags {
		bits[i] = c.createLoad(flag, Int{Width: 1}, name)
	}
	return newSlotMask(bits)
}

// groupYielded is the bit that says whether the slots of group yielded: some
// source's did. It is nil when the last one always yields.
func (c *Compiler) groupYielded(n loweredNode, group []int) llvm.Value {
	yielded := n.sources[len(n.sources)-1].yielded.at(group[0])
	if yielded.IsNil() {
		return yielded
	}
	for _, src := range n.sources[:len(n.sources)-1] {
		yielded = c.builder.CreateOr(src.yielded.at(group[0]), yielded, "first_any_yielded")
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
	return len(n.sources) > 1 || !n.sources[0].yielded.at(group[0]).IsNil()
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
	if yielded := last.yielded.at(slot); !yielded.IsNil() && m.OnSkip != pir.NoSkipPolicy {
		binding, _ := Get(c.Scopes, m.Target.Name)
		held := c.derefIfPointer(binding, "commit_held")
		value = &Symbol{Val: c.builder.CreateSelect(yielded, value.Val, held.Val, "commit_select"), Type: value.Type}
	}
	for k := len(n.sources) - 2; k >= 0; k-- {
		other := c.derefIfPointer(slotAt(n.sources[k].out, slot), "commit_value")
		value = &Symbol{Val: c.builder.CreateSelect(n.sources[k].yielded.at(slot), other.Val, value.Val, "commit_select"), Type: value.Type}
	}
	return value
}

// landSources commits the slots of group of a node's outcome from the first of
// its sources, from index i on, whose slots yielded, and releases what each
// one before it built for them.
func (c *Compiler) landSources(plan *pir.AssignPlan, n loweredNode, group []int, i int) {
	src := n.sources[i]
	c.withCondBranch(src.yielded.at(group[0]), "assign_write", func() {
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

// dropUnneeded releases each slot of n's sources that a node built even though
// its context did not need it: where the slot was built and did not run.
func (c *Compiler) dropUnneeded(plan *pir.AssignPlan, n loweredNode) {
	for _, src := range n.sources {
		for _, ref := range plan.Unneeded {
			if ref.Outcome != src.id {
				continue
			}
			idle := c.builder.CreateNot(src.ranAt(ref.Slot), "slot_idle")
			c.withCondBranch(c.andConds(src.built.at(ref.Slot), idle, "unneeded"), "unneeded", func() {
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
	if n.sources[i].yielded.width > 1 {
		c.dropDiscarded(plan, n, i+1)
		return
	}
	c.withCondBranch(c.builder.CreateNot(n.sources[i].yielded.at(0), "discard_failed"), "discard_fallback", func() {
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
// built: one branch when all slots share a built bit (a multi-output call or
// whole-node run), and one per slot where built varies by slot (a slotwise
// operator).
func (c *Compiler) dropBuiltSlots(refs []pir.OutcomeRef, src loweredSource, loadName string) {
	own := sourceSlots(src, nil)
	if !namesSlots(refs, src.id, own) {
		return
	}
	if bit, shared := src.built.sharedBit(own); shared {
		c.withCondBranch(bit, "ran", func() {
			c.dropSourceSlots(refs, src, own, loadName)
		}, nil)
		return
	}
	for _, slot := range own {
		if !namesSlots(refs, src.id, []int{slot}) {
			continue
		}
		c.withCondBranch(src.built.at(slot), "ran", func() {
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
