package compiler

import (
	"fmt"
	"slices"

	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/pir"
	"tinygo.org/x/go-llvm"
)

// slotMask is a per-slot boolean mask of a fixed positive width (guaranteed by
// PIR validation rejecting zero-output value nodes): a context's need, a
// node's yielded slots, or the slots a node built. bits is either nil (every
// slot unconditionally set) or a slice of width non-nil i1 values. Width
// mismatches panic in checkWidth; transitions between a repeated scalar (width
// 1) and a multi-slot consumer go through explicit helpers (anyOf,
// spreadScalarYield, operandNeed).
type slotMask struct {
	width int
	bits  []llvm.Value
}

// repeatBit returns a width-slot mask where every slot carries bit.
func repeatBit(bit llvm.Value, width int) slotMask {
	if bit.IsNil() {
		return slotMask{width: width}
	}
	bits := make([]llvm.Value, width)
	for i := range bits {
		bits[i] = bit
	}
	return slotMask{width: width, bits: bits}
}

// checkWidth panics when m's width does not match width.
func (m slotMask) checkWidth(width int) {
	if m.width != width {
		panic(fmt.Sprintf("internal: slot mask width %d does not match %d", m.width, width))
	}
}

// at returns slot i's bit (nil when unconditionally set).
func (m slotMask) at(i int) llvm.Value {
	if m.bits != nil {
		return m.bits[i]
	}
	return llvm.Value{}
}

// uniformBit reports whether every slot of m carries the exact same bit value
// (nil when every slot is unconditionally set).
func (m slotMask) uniformBit() (llvm.Value, bool) {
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

// loweredValue is a node's result: its slot values paired with the width-typed
// mask of slots that yielded. A missing yield mask (yielded.bits == nil) means
// every needed slot yielded; built lives on loweredSource.
type loweredValue struct {
	out     []*Symbol
	yielded slotMask
}

// loweredSource is one eval or check that can supply a node's outcome, or the
// node an align repeats, after it ran: its slots, in memory where it ran on a
// path of its own (out may hold one value its slots share), the slots it built
// and those that yielded, and which of a mapping's transfers its value takes,
// the plan's suppliers before it counted. An align's suppliers take one: none
// is owned or takes over its owner's value.
type loweredSource struct {
	id       pir.OutcomeID
	out      []*Symbol
	built    slotMask
	yielded  slotMask
	transfer int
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

	admitted := c.foldMask(c.lowerTested(cond, slotMask{width: pir.SlotCount(cond)}))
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
func (c *Compiler) lowerTested(node pir.Node, need slotMask) slotMask {
	need.checkWidth(pir.SlotCount(node))

	switch n := node.(type) {
	case *pir.First:
		yielded := c.clearedFlags("first_tested.mem", len(n.Types))
		c.lowerTestedFirst(n.Sides, need, yielded)
		return c.loadMask(yielded, len(n.Types), "first_tested")
	case *pir.Last:
		yielded := c.clearedFlags("last_yielded.mem", len(n.Types))
		c.lowerTestedLast(n.Sides, need, yielded)
		return c.loadMask(yielded, len(n.Types), "last_yielded")
	}

	src := c.lowerSource(node.(pir.Supplier), need)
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
func (c *Compiler) lowerTestedSide(side []pir.Node, need slotMask) slotMask {
	switch n := side[len(side)-1].(type) {
	case *pir.Align:
		need.checkWidth(len(n.Types))
		own := c.lowerTested(side[len(side)-2], slotMask{width: 1})
		return c.spreadScalarYield(need, own, "align_yielded")
	case *pir.All:
		child := side[len(side)-2]
		allHeld := c.foldMask(c.lowerTested(child, slotMask{width: pir.SlotCount(child)}))
		return c.andMaskWithBit(need, allHeld, "all_yielded")
	}
	val := side[len(side)-1]
	if pir.SlotCount(val) == 1 && need.width > 1 {
		own := c.lowerTested(val, slotMask{width: 1})
		return c.spreadScalarYield(need, own, "need")
	}
	return c.lowerTested(val, need)
}

// lowerTestedFirst runs the first of sides under need into yielded and, for
// the needed slots it left empty, the sides after it.
func (c *Compiler) lowerTestedFirst(sides [][]pir.Node, need slotMask, yielded []llvm.Value) {
	held := c.lowerTestedSide(sides[0], need)
	c.storeYields(yielded, need, held)
	if len(sides) == 1 {
		return
	}

	missing := c.narrowMask(need, c.notMask(held, "first_failed"))
	c.withNeed(missing, "first_fallback", func(inner slotMask) {
		c.lowerTestedFirst(sides[1:], inner, yielded)
	})
}

// lowerTestedLast runs the first of sides under need and, for the needed
// slots it yielded, the sides after it; the final side sets yielded.
func (c *Compiler) lowerTestedLast(sides [][]pir.Node, need slotMask, yielded []llvm.Value) {
	held := c.lowerTestedSide(sides[0], need)
	if len(sides) == 1 {
		c.storeYields(yielded, need, held)
		return
	}

	c.withNeed(held, "last_next", func(inner slotMask) {
		c.lowerTestedLast(sides[1:], inner, yielded)
	})
}

// anyOf converts a consumer need mask into a width-1 need ("any consumer slot
// needs the repeated scalar").
func (c *Compiler) anyOf(need slotMask) slotMask {
	if bit, uniform := need.uniformBit(); uniform {
		return repeatBit(bit, 1)
	}
	return repeatBit(c.orSlotConds(need.bits, "need_any"), 1)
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
	if need.bits == nil {
		return held
	}
	if held.bits == nil {
		return need
	}
	if nb, nu := need.uniformBit(); nu {
		if hb, hu := held.uniformBit(); hu {
			return repeatBit(c.builder.CreateAnd(nb, hb, "need"), need.width)
		}
	}
	out := make([]llvm.Value, need.width)
	for i := range out {
		out[i] = c.builder.CreateAnd(need.bits[i], held.bits[i], fmt.Sprintf("need_%d", i))
	}
	return slotMask{width: need.width, bits: out}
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
	for i, bit := range m.bits {
		negated[i] = c.builder.CreateNot(bit, name)
	}
	return slotMask{width: m.width, bits: negated}
}

// orMasks ORs two masks of identical width slot by slot.
func (c *Compiler) orMasks(a, b slotMask, name string) slotMask {
	b.checkWidth(a.width)
	if a.bits == nil || b.bits == nil {
		return slotMask{width: a.width}
	}
	out := make([]llvm.Value, a.width)
	for i := range out {
		out[i] = c.builder.CreateOr(a.bits[i], b.bits[i], name)
	}
	return slotMask{width: a.width, bits: out}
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
	for i, mb := range m.bits {
		out[i] = c.builder.CreateAnd(mb, bit, name)
	}
	return slotMask{width: m.width, bits: out}
}

// operandNeed converts a parent operator's or comparison's need to operand's
// width: identical when widths match, and a width-1 unconditional mask when a
// single-slot operand is repeated into several slots (the parent runs only
// where some consumer slot is needed, so the scalar is needed whole once
// entered).
func (c *Compiler) operandNeed(operand ast.Expression, parentNeed slotMask) slotMask {
	if len(c.ExprCache[key(c.FuncNameMangled, operand)].OutTypes) == 1 && parentNeed.width > 1 {
		return slotMask{width: 1}
	}
	return parentNeed
}

// withNeed runs body where some slot need names is needed, handing it the
// need of the same width that body runs under: when every slot of need shares
// one bit, that bit is the branch itself, so every slot is needed inside body.
func (c *Compiler) withNeed(need slotMask, name string, body func(slotMask)) {
	c.withNeedElse(need, name, body, nil)
}

// withNeedElse is withNeed with an optional else branch run when no slot of
// need survives.
func (c *Compiler) withNeedElse(need slotMask, name string, body func(slotMask), onElse func()) {
	if bit, uniform := need.uniformBit(); uniform {
		c.withCondBranch(bit, name, func() { body(slotMask{width: need.width}) }, onElse)
		return
	}
	c.withCondBranch(c.orSlotConds(need.bits, "need_any"), name, func() { body(need) }, onElse)
}

// storeYields records in flags the slots a side yielded (held is already
// narrowed to need). Where need.bits is nil every slot was empty before the
// side ran, so the bits are stored directly; otherwise they join what earlier
// sides set.
func (c *Compiler) storeYields(flags []llvm.Value, need, held slotMask) {
	need.checkWidth(len(flags))
	held.checkWidth(len(flags))
	i1 := Int{Width: 1}
	for i, flag := range flags {
		bit := c.trueIfNil(held.at(i))
		if need.bits != nil {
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
			src := c.lowerSource(n, slotMask{width: pir.SlotCount(n)})
			nodes = append(nodes, loweredNode{id: src.id, sources: []loweredSource{src}, groups: landingGroups(n)})
		case *pir.First:
			nodes = append(nodes, c.lowerSelection(n.Result, n, firstFlags))
		case *pir.Last:
			nodes = append(nodes, c.lowerSelection(n.Result, n, lastFlags))
		}
	}
	return nodes
}

// lowerSource runs an eval or a check under need (width matching sup's slots),
// executes any inline releases whose values die immediately after sup (owned
// selections, Tested, Skipped, Unneeded), and returns its outcome with the
// masks saying which slots were built and which yielded.
func (c *Compiler) lowerSource(sup pir.Supplier, need slotMask) loweredSource {
	n := pir.SlotCount(sup)
	need.checkWidth(n)
	plan := c.currentStmtCtx().plan
	sels := pir.SelectionsOf(sup)
	if len(sels) == 0 {
		return c.lowerLeafSource(plan, sup, need)
	}
	return c.lowerSelectedSource(plan, sup, sels, need)
}

// lowerLeafSource lowers an eval or a check with no selections under need and
// emits its inline Tested, Skipped, and Unneeded drops right after it runs.
func (c *Compiler) lowerLeafSource(plan *pir.AssignPlan, sup pir.Supplier, need slotMask) loweredSource {
	n := pir.SlotCount(sup)
	if check, isCheck := sup.(*pir.Check); isCheck {
		built := need
		if pir.BuildsTogether(check) {
			built = slotMask{width: n}
		}
		res := c.compareSlots(check, need)
		src := loweredSource{id: check.Result, out: res.out, built: built, yielded: res.yielded}
		c.dropInlineSkipped(plan.Skipped, src, need)
		c.dropInlineUnneeded(plan.Unneeded, src, need)
		c.dropBuiltSlots(plan.Tested, src, "check_free")
		return src
	}

	ev := sup.(*pir.Eval)
	res := c.lowerEval(ev, need)
	built := need
	if ev.Checked {
		built = res.yielded
	} else if pir.BuildsTogether(ev) {
		built = slotMask{width: n}
	}
	src := loweredSource{id: ev.Result, out: res.out, built: built, yielded: res.yielded}
	c.dropInlineUnneeded(plan.Unneeded, src, need)
	c.dropBuiltSlots(plan.Tested, src, "check_free")
	return src
}

// selectionLowering holds the shared state across the recursive selection
// chain of one eval or check that has Selections.
type selectionLowering struct {
	plan         *pir.AssignPlan
	sup          pir.Supplier
	sels         []pir.SelectionRef
	values       map[ast.Expression][]*Symbol
	staged       []*Symbol
	yieldedFlags []llvm.Value
	builtFlags   []llvm.Value
}

// lowerSelectedSource runs sup's selections first, in plan order, narrowing
// need after each, runs sup's own work and inline releases only where some
// slot survives, and returns staged outputs with exact post-selection built
// and yielded masks.
func (c *Compiler) lowerSelectedSource(plan *pir.AssignPlan, sup pir.Supplier, sels []pir.SelectionRef, need slotMask) loweredSource {
	n := pir.SlotCount(sup)
	yieldedFlags := c.clearedFlags("sel_yielded.mem", n)
	var builtFlags []llvm.Value
	builtFromYield := false
	if ev, isEval := sup.(*pir.Eval); isEval && (ev.Checked || !pir.BuildsTogether(ev)) {
		builtFromYield = true
	} else if pir.BuildsTogether(sup) {
		builtFlags = []llvm.Value{c.clearedFlag("sel_built.mem")}
	} else {
		builtFlags = c.clearedFlags("sel_built.mem", n)
	}

	st := &selectionLowering{
		plan:         plan,
		sup:          sup,
		sels:         sels,
		values:       make(map[ast.Expression][]*Symbol, len(sels)),
		yieldedFlags: yieldedFlags,
		builtFlags:   builtFlags,
	}
	c.lowerWithSelections(st, 0, need, nil)

	yielded := c.loadMask(yieldedFlags, n, "sel_yielded")
	var built slotMask
	switch {
	case builtFromYield:
		built = yielded
	case len(builtFlags) == 1 && n > 1:
		built = repeatBit(c.createLoad(builtFlags[0], Int{Width: 1}, "sel_built"), n)
	default:
		built = c.loadMask(builtFlags, n, "sel_built")
	}

	var id pir.OutcomeID
	if ch, isCheck := sup.(*pir.Check); isCheck {
		id = ch.Result
	} else {
		id = sup.(*pir.Eval).Result
	}
	return loweredSource{id: id, out: st.staged, built: built, yielded: yielded}
}

// lowerWithSelections recursively evaluates st.sels from idx on under need,
// entering a guarded region after each selection so non-taken owned selections
// are released at last use (and on intervening failed-check exits) and a taken
// bare-left owned selection (takenSym) is released if any later selection
// fails before st.sup runs.
func (c *Compiler) lowerWithSelections(st *selectionLowering, idx int, need slotMask, takenSym *Symbol) {
	if idx == len(st.sels) {
		c.lowerSelectedBody(st, need)
		return
	}

	sel := st.sels[idx]
	selNode := st.plan.Find(sel.Outcome)
	selNeed := need
	if pir.SlotCount(selNode) == 1 && need.width > 1 {
		selNeed = slotMask{width: 1}
	}

	var res loweredValue
	if selEval, isEval := selNode.(*pir.Eval); isEval {
		src := c.lowerSource(selEval, selNeed)
		res = loweredValue{out: src.out, yielded: src.yielded}
	} else {
		res = c.lowerWhole(selNode, selNeed)
	}

	ownedSel := isOwnedSelection(selNode)
	taken := pir.TakesSelection(st.sup, sel)
	var onFail func()
	if takenSym != nil {
		onFail = func() { c.freeSymbolValue(takenSym, "sel_exit_free") }
	}

	if res.yielded.width == 1 {
		c.withCondBranch(res.yielded.at(0), "sel", func() {
			c.continueSelection(st, idx, need, sel, res.out, ownedSel, taken, takenSym)
		}, onFail)
		return
	}

	nextNeed := c.narrowMask(need, res.yielded)
	c.withNeedElse(nextNeed, "sel", func(inner slotMask) {
		c.continueSelection(st, idx, inner, sel, res.out, ownedSel, taken, takenSym)
	}, onFail)
}

// continueSelection runs strictly inside the surviving branch after selection
// idx succeeded: loads the selection's value, binds it in st.values, recurses
// to remaining selections / st.sup, and releases a non-taken owned selection
// immediately upon exit.
func (c *Compiler) continueSelection(st *selectionLowering, idx int, need slotMask, sel pir.SelectionRef, out []*Symbol, ownedSel, taken bool, takenSym *Symbol) {
	derefed := c.derefSlots(out)
	st.values[sel.Expr] = derefed
	nextTaken := takenSym
	if ownedSel && taken {
		nextTaken = derefed[0]
	}
	c.lowerWithSelections(st, idx+1, need, nextTaken)
	if ownedSel && !taken {
		c.freeSymbolValue(derefed[0], "sel_free")
	}
}

// lowerSelectedBody runs st.sup's own work inside the post-selection surviving
// branch, stages its result into entry-block allocas, records its built and
// yielded flags, and emits inline Skipped, Unneeded, and Tested drops.
func (c *Compiler) lowerSelectedBody(st *selectionLowering, need slotMask) {
	n := pir.SlotCount(st.sup)
	if ch, isCheck := st.sup.(*pir.Check); isCheck {
		left, right, rightIsLeaf := c.slotwiseOperands(ch.Expr, need, st.values)
		c.compareEach(ch.Expr, need, left, right, rightIsLeaf, st.yieldedFlags, st.values)

		out := make([]*Symbol, n)
		for i := range out {
			out[i] = slotAt(left, i)
		}
		st.staged = c.stageSlots(out, "check_left.mem")
		c.recordSelectedBuilt(st.builtFlags, ch, need)

		localBuilt := need
		if pir.BuildsTogether(ch) {
			localBuilt = slotMask{width: n}
		}
		held := c.loadMask(st.yieldedFlags, n, "check_held")
		localSrc := loweredSource{id: ch.Result, out: out, built: localBuilt, yielded: held}
		c.dropInlineSkipped(st.plan.Skipped, localSrc, need)
		c.dropInlineUnneeded(st.plan.Unneeded, localSrc, need)
		c.dropBuiltSlots(st.plan.Tested, localSrc, "check_free")
		return
	}

	ev := st.sup.(*pir.Eval)
	if ev.Checked {
		res := c.lowerCheckedRead(ev.Expr.(*ast.ArrayRangeExpression), st.values)
		st.staged = res.out
		c.createStore(res.yielded.at(0), st.yieldedFlags[0], Int{Width: 1})
		localSrc := loweredSource{id: ev.Result, out: res.out, built: res.yielded, yielded: res.yielded}
		c.dropBuiltSlots(st.plan.Tested, localSrc, "check_free")
		return
	}

	out, _ := c.slotwiseValue(ev.Expr, need, st.values)
	stagedOut := make([]*Symbol, n)
	for i := range stagedOut {
		stagedOut[i] = slotAt(out, i)
	}
	st.staged = c.stageSlots(stagedOut, "eval_sel.mem")
	c.storeMask(st.yieldedFlags, need)
	c.recordSelectedBuilt(st.builtFlags, ev, need)

	localBuilt := need
	if pir.BuildsTogether(ev) {
		localBuilt = slotMask{width: n}
	}
	localSrc := loweredSource{id: ev.Result, out: stagedOut, built: localBuilt, yielded: need}
	c.dropInlineUnneeded(st.plan.Unneeded, localSrc, need)
	c.dropBuiltSlots(st.plan.Tested, localSrc, "check_free")
}

// recordSelectedBuilt sets builtFlags inside the surviving post-selection body.
func (c *Compiler) recordSelectedBuilt(builtFlags []llvm.Value, sup pir.Supplier, need slotMask) {
	if builtFlags == nil {
		return
	}
	if pir.BuildsTogether(sup) {
		i1 := Int{Width: 1}
		c.createStore(llvm.ConstInt(c.mapToLLVMType(i1), 1, false), builtFlags[0], i1)
		return
	}
	c.storeMask(builtFlags, need)
}

// isOwnedSelection reports a checked-eval selection whose slot owns heap state.
func isOwnedSelection(node pir.Node) bool {
	ev, isEval := node.(*pir.Eval)
	return isEval && len(ev.Slots) == 1 && ev.Slots[0].Ownership == pir.Owned
}

// commitValues lands every node's mappings, then runs the release block
// (discards and replaced old values).
func (c *Compiler) commitValues(plan *pir.AssignPlan, nodes []loweredNode, replaced map[string]*Symbol) {
	for _, n := range nodes {
		for _, group := range n.groups {
			c.landGroup(plan, n, group)
		}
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

// wholeFlags names the flags of the sources of a node taken whole.
var wholeFlags = flagNames{ran: "whole_ran", yielded: "whole_yielded"}

// lowerWhole runs a node taken as one value, a check's selection or a node an
// align repeats, where some slot need names is needed (need's width must match
// node's slots), and returns its value, each slot taking the first source that
// yielded it, and the mask of slots that yielded (nil bits where every needed
// slot did). Its flags are cleared before it runs, so they read false where it
// did not.
func (c *Compiler) lowerWhole(node pir.Node, need slotMask) loweredValue {
	n := pir.SlotCount(node)
	flags := c.appendSideFlags(nil, node, false, n, wholeFlags)
	sources := make([]loweredSource, len(flags))
	c.withNeed(need, "whole", func(inner slotMask) {
		c.lowerSupplying(node, inner, "", sources, flags)
	})
	c.loadSources(sources, flags, n, wholeFlags)
	values := c.selectedValues(sources, n)
	if !node.(pir.Outcome).MayFail() {
		return loweredValue{out: values, yielded: slotMask{width: n}}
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
	return slotMask{width: n, bits: yielded}
}

// compareSlots compares a check without selections slot by slot: whole where
// every slot is needed, and otherwise only the needed slots.
func (c *Compiler) compareSlots(ch *pir.Check, need slotMask) loweredValue {
	if need.bits == nil {
		return c.compareOperands(ch.Expr, len(ch.Slots))
	}
	return c.slotwiseCheck(ch, need)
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
	return loweredValue{out: out, yielded: slotMask{width: n, bits: held}}
}

// lowerEval compiles one selection-free eval under need (width matching ev's
// slots) and returns its outcome with the mask of slots that yielded (nil bits
// for an eval that always yields). A checked eval is a single array read that
// fetches only on the in-bounds path and builds nothing on OOB.
func (c *Compiler) lowerEval(ev *pir.Eval, need slotMask) loweredValue {
	n := len(ev.Slots)
	need.checkWidth(n)
	if !ev.Checked {
		return loweredValue{out: c.evalSlots(ev, need), yielded: slotMask{width: n}}
	}
	return c.lowerCheckedRead(ev.Expr.(*ast.ArrayRangeExpression), nil)
}

// lowerCheckedRead lowers one checked array index read: evaluates Array and
// Range recursively reusing any split selections in selectionValues, checks
// bounds, and fetches the element or subarray only on the in-bounds path into
// entry-block storage (building nothing on OOB). Temporary array sources not
// owned by a split selection are released on both paths.
func (c *Compiler) lowerCheckedRead(expr *ast.ArrayRangeExpression, selectionValues map[ast.Expression][]*Symbol) loweredValue {
	arraySym := c.selectedScalar(expr.Array, selectionValues)
	idxSym := c.selectedScalar(expr.Range, selectionValues)

	if _, isSel := selectionValues[expr.Array]; !isSel {
		defer c.freeTemporary(expr.Array, []*Symbol{arraySym})
	}

	arrType := arraySym.Type.(Array)
	resultType := arrayIndexResultType(arrType)
	idxVal := c.normalizeArrayIndex(idxSym)

	inBounds := c.arrayIndexInBounds(arraySym, arrType.ElemType, idxVal)
	outPtr := c.createEntryBlockAlloca(c.mapToLLVMType(resultType), "arr_get.mem")
	c.withCondBranch(inBounds, "arr_get", func() {
		c.createStore(c.arrayElementAt(arraySym, idxVal).Val, outPtr, resultType)
	}, nil)

	return loweredValue{
		out:     []*Symbol{{Val: outPtr, Type: Ptr{Elem: resultType}}},
		yielded: repeatBit(inBounds, 1),
	}
}

// evalSlots compiles an eval whole where every slot is needed, and otherwise
// only its needed slots.
func (c *Compiler) evalSlots(ev *pir.Eval, need slotMask) []*Symbol {
	if need.bits == nil {
		return c.compileExpression(ev.Expr, nil)
	}
	out, _ := c.slotwiseValue(ev.Expr, need, nil)
	return out
}

// slotwiseValue compiles expr under need (whose width must match expr's slot
// count) in evaluation order and returns its value per slot, and whether expr
// is a leaf: a node of no operator or of one slot, which runs whole wherever
// some slot is needed, every slot it feeds reading its one value, or one of a
// node's selections, whose value its node gives. What a leaf operand built is
// released once, after the work that reads it (unless owned by selectionValues,
// which PIR's own drop releases). An operator over several slots or holding a
// selection compiles its operands first (converting width explicitly via
// operandNeed), then each needed slot's work on that slot's own path, staged
// in memory.
func (c *Compiler) slotwiseValue(expr ast.Expression, need slotMask, selectionValues map[ast.Expression][]*Symbol) ([]*Symbol, bool) {
	types := c.ExprCache[key(c.FuncNameMangled, expr)].OutTypes
	need.checkWidth(len(types))
	if values, isSelection := selectionValues[expr]; isSelection {
		return values, true
	}
	if rl, isRange := expr.(*ast.RangeLiteral); isRange && holdsSelection(rl, selectionValues) {
		return c.evalRangeLiteral(rl, selectionValues), true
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
			if _, isSel := selectionValues[operand]; !isSel {
				c.freeTemporary(operand, values[j])
			}
		}
	}

	out := make([]*Symbol, len(types))
	for i, t := range types {
		out[i] = &Symbol{Val: c.createLoad(mems[i], t, "slot_value"), Type: t}
	}
	return out, whole
}

// evalRangeLiteral constructs a Range descriptor whose bounds hold split
// selections, reusing each selection via slotwiseValue.
func (c *Compiler) evalRangeLiteral(rl *ast.RangeLiteral, selectionValues map[ast.Expression][]*Symbol) []*Symbol {
	start := c.selectedScalar(rl.Start, selectionValues).Val
	stop := c.selectedScalar(rl.Stop, selectionValues).Val
	var step llvm.Value
	if rl.Step != nil {
		step = c.selectedScalar(rl.Step, selectionValues).Val
	}
	rangeType := Range{Iter: Int{Width: 64}}
	return []*Symbol{{Type: rangeType, Val: c.newRange(start, stop, step, rangeType)}}
}

// selectedScalar compiles expr, an operand of one slot, as slotwiseValue does,
// reusing what selectionValues gives the selections it holds, and loads it
// where it sits in memory.
func (c *Compiler) selectedScalar(expr ast.Expression, selectionValues map[ast.Expression][]*Symbol) *Symbol {
	values, _ := c.slotwiseValue(expr, slotMask{width: 1}, selectionValues)
	return c.derefIfPointer(values[0], "")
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

// holdsSelection reports an expression that is, or holds below its operators
// or range literal bounds, one of a node's selections.
func holdsSelection(expr ast.Expression, selectionValues map[ast.Expression][]*Symbol) bool {
	if len(selectionValues) == 0 {
		return false
	}
	if _, isSelection := selectionValues[expr]; isSelection {
		return true
	}
	switch e := expr.(type) {
	case ast.Operation:
		for _, operand := range e.Operands() {
			if holdsSelection(operand, selectionValues) {
				return true
			}
		}
	case *ast.RangeLiteral:
		for _, child := range ast.ExprChildren(e) {
			if holdsSelection(child, selectionValues) {
				return true
			}
		}
	}
	return false
}

// slotwiseCheck compares a check of several slots under need, its operands
// compiled as slotwiseValue compiles them, and returns its outcome, the left
// operand slot by slot, and the mask of slots that held; a slot no one needed
// holds neither.
func (c *Compiler) slotwiseCheck(ch *pir.Check, need slotMask) loweredValue {
	left, right, rightIsLeaf := c.slotwiseOperands(ch.Expr, need, nil)
	held := c.clearedFlags("check_held.mem", len(ch.Slots))
	c.compareEach(ch.Expr, need, left, right, rightIsLeaf, held, nil)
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
// is released here unless owned by selectionValues (which PIR's drop frees).
func (c *Compiler) compareEach(cmp *ast.InfixExpression, need slotMask, left, right []*Symbol, rightIsLeaf bool, held []llvm.Value, selectionValues map[ast.Expression][]*Symbol) {
	for i := range held {
		c.withCondBranch(need.at(i), "slot_need", func() {
			c.compareSlot(cmp.Operator, slotAt(left, i), slotAt(right, i), !rightIsLeaf, held[i])
		}, nil)
	}
	if rightIsLeaf {
		if _, isSel := selectionValues[cmp.Right]; !isSel {
			c.freeTemporary(cmp.Right, right)
		}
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
	built    []llvm.Value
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
func (c *Compiler) lowerSelection(id pir.OutcomeID, node pir.Node, names flagNames) loweredNode {
	n := pir.SlotCount(node)
	flags := c.appendSideFlags(nil, node, false, n, names)
	sources := make([]loweredSource, len(flags))
	c.lowerSupplying(node, slotMask{width: n}, "", sources, flags)
	c.loadSources(sources, flags, n, names)
	return loweredNode{id: id, sources: sources, groups: landingGroups(node)}
}

// loadSources reads into sources the flags a selection of n slots set for
// them, once it ran: which slots each built and which it yielded, through the
// align it sits behind.
func (c *Compiler) loadSources(sources []loweredSource, flags []sideFlags, n int, names flagNames) {
	transfer := 0
	for i := range sources {
		sources[i].transfer = transfer
		transfer += flags[i].supplies
		c.loadSourceFlags(&sources[i], flags[i], n, names)
	}
}

// loadSourceFlags populates one source's built and yielded masks from its
// cleared entry-block flags after its selection's branches rejoin.
func (c *Compiler) loadSourceFlags(src *loweredSource, flag sideFlags, n int, names flagNames) {
	switch {
	case flag.align != nil:
		// built tracks whether the aligned side was entered, not whether an
		// inner short-circuiting supplier (e.g. a && b) actually built its
		// value; safe today because planSideEligible excludes repeated owned
		// values.
		src.built = c.anyOf(c.loadMask(flag.align, n, "align_needed"))
	case flag.built != nil:
		src.built = c.loadMask(flag.built, n, names.ran+"_slot")
	default:
		var ran llvm.Value
		if !flag.ran.IsNil() {
			ran = c.createLoad(flag.ran, Int{Width: 1}, names.ran)
		}
		src.built = repeatBit(ran, n)
	}
	src.yielded = c.loadSourceYield(flag, n, names.yielded)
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

	sup := node.(pir.Supplier)
	if n > 1 {
		var ran llvm.Value
		var built []llvm.Value
		if pir.BuildsTogether(sup) {
			ran = c.clearedFlag(names.ran + ".mem")
		} else {
			built = c.clearedFlags(names.ran+"_slot.mem", n)
		}
		return append(flags, sideFlags{
			ran:      ran,
			built:    built,
			yielded:  c.clearedFlags(names.yielded+".mem", n),
			supplies: 1,
		})
	}

	own := sideFlags{supplies: 1}
	if inLast || runsBranched(sup) {
		own.ran = c.clearedFlag(names.ran + ".mem")
		if inLast {
			own.yielded = []llvm.Value{own.ran}
		}
	}
	if node.(pir.Outcome).MayFail() {
		own.yielded = []llvm.Value{c.clearedFlag(names.yielded + ".mem")}
	}
	return append(flags, own)
}

// runsBranched reports a supplier whose own work runs on a branch of its own:
// a checked read, which fetches only in bounds, or any node with selections,
// which runs only where they yielded. It may build nothing where it is
// entered, and it stages its value in memory where its work runs.
func runsBranched(sup pir.Supplier) bool {
	if len(pir.SelectionsOf(sup)) > 0 {
		return true
	}
	ev, isEval := sup.(*pir.Eval)
	return isEval && ev.Checked
}

// appendSideSourceFlags adds the flags of the sources a side supplies, as
// appendSideFlags adds a node's. The node an align repeats is taken whole, as
// one source of one slot, which yields where its own bit says, a bit it keeps
// only where it can fail, beside the align's need, a bit per slot; that need
// already says where the side ran.
func (c *Compiler) appendSideSourceFlags(flags []sideFlags, side []pir.Node, inLast bool, n int, names flagNames) []sideFlags {
	align, isAlign := side[len(side)-1].(*pir.Align)
	if !isAlign {
		return c.appendSideFlags(flags, side[len(side)-1], inLast, n, names)
	}

	whole := sideFlags{align: c.clearedFlags("align_need.mem", len(align.Types)), supplies: len(pir.SideSuppliers(side))}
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
func (c *Compiler) lowerSupplying(node pir.Node, need slotMask, slot string, sources []loweredSource, flags []sideFlags) {
	need.checkWidth(pir.SlotCount(node))
	switch n := node.(type) {
	case *pir.First:
		c.lowerSides(n.Sides, need, sources, flags)
	case *pir.Last:
		c.lowerLastSides(n.Sides, need, sources, flags)
	default:
		sources[0] = c.lowerStaged(node.(pir.Supplier), need, slot, flags[0])
	}
}

// lowerSide runs a side whose value a mapping takes, as lowerSupplying runs a
// node. The node an align repeats has one slot, so it is entered whole and
// taken as one value, staged in memory named slot, which its own sources chose
// where they ran; the align records need and leaves provisional un-narrowed
// yield bits for sideYielded before loadSources populates the final masks.
func (c *Compiler) lowerSide(side []pir.Node, need slotMask, slot string, sources []loweredSource, flags []sideFlags) {
	align, isAlign := side[len(side)-1].(*pir.Align)
	if !isAlign {
		c.lowerSupplying(side[len(side)-1], need, slot, sources, flags)
		return
	}

	c.storeMask(flags[0].align, need)
	res := c.lowerWhole(side[len(side)-2], slotMask{width: 1})
	// built and the post-rejoin yielded mask are populated by loadSources.
	sources[0] = loweredSource{
		id:      align.Source,
		out:     c.stageSlots(res.out, slot),
		yielded: repeatBit(res.yielded.at(0), len(align.Types)),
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
func (c *Compiler) lowerSides(sides [][]pir.Node, need slotMask, sources []loweredSource, flags []sideFlags) {
	k := sideSourceCount(sides[0])
	c.lowerSide(sides[0], need, "first_side.mem", sources[:k], flags[:k])
	if len(sides) == 1 {
		return
	}

	failed := c.notMask(c.sideYielded(sides[0], sources[:k], flags[:k]), "first_failed")
	c.withNeed(c.narrowMask(need, failed), "first_fallback", func(inner slotMask) {
		c.lowerSides(sides[1:], inner, sources[k:], flags[k:])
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
func (c *Compiler) lowerLastSides(sides [][]pir.Node, need slotMask, sources []loweredSource, flags []sideFlags) {
	if len(sides) == 1 {
		c.lowerSide(sides[0], need, "last_side.mem", sources, flags)
		return
	}

	held := c.lowerTestedSide(sides[0], need)
	c.withNeed(held, "last_next", func(inner slotMask) {
		c.lowerLastSides(sides[1:], inner, sources, flags)
	})
}

// lowerStaged runs an eval or a check inside a first or a last under need,
// stages its value in memory named slot unless it ran branched, which staged
// it already, and records its built and yielded flags.
func (c *Compiler) lowerStaged(sup pir.Supplier, need slotMask, slot string, flags sideFlags) loweredSource {
	i1 := Int{Width: 1}
	src := c.lowerSource(sup, need)
	if !runsBranched(sup) {
		src.out = c.stageSlots(src.out, slot)
	}

	if !flags.ran.IsNil() {
		c.createStore(c.trueIfNil(src.built.at(0)), flags.ran, i1)
	}
	if flags.built != nil {
		c.storeMask(flags.built, src.built)
	}
	if flags.yielded != nil {
		if len(flags.yielded) == 1 {
			if src.yielded.bits != nil {
				c.createStore(src.yielded.at(0), flags.yielded[0], i1)
			}
		} else {
			c.storeMask(flags.yielded, c.narrowMask(need, src.yielded))
		}
	}
	return src
}

// stageSlots stages each slot value in entry-block memory named slot, so the
// commit reads it where its source yielded.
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

// loadMask reads each flag into a width-checked slotMask, returning a mask
// with nil bits when flags is nil.
func (c *Compiler) loadMask(flags []llvm.Value, width int, name string) slotMask {
	if flags == nil {
		return slotMask{width: width}
	}
	bits := make([]llvm.Value, len(flags))
	for i, flag := range flags {
		bits[i] = c.createLoad(flag, Int{Width: 1}, name)
	}
	m := slotMask{width: len(flags), bits: bits}
	m.checkWidth(width)
	return m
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
// its sources, from index i on, whose slots yielded. Failed checks already
// released their temporaries inline right after running.
func (c *Compiler) landSources(plan *pir.AssignPlan, n loweredNode, group []int, i int) {
	src := n.sources[i]
	var onMiss func()
	if i+1 < len(n.sources) {
		onMiss = func() { c.landSources(plan, n, group, i+1) }
	}
	c.withCondBranch(src.yielded.at(group[0]), "assign_write", func() {
		c.commitSource(plan, n, group, i)
	}, onMiss)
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

// dropInlineSkipped releases each owned slot of src that skipped names where
// the slot was needed and failed its comparison, immediately after the check
// runs (before any fallback or sibling).
func (c *Compiler) dropInlineSkipped(skipped []pir.OutcomeRef, src loweredSource, need slotMask) {
	for _, ref := range skipped {
		if ref.Outcome != src.id {
			continue
		}
		failed := c.builder.CreateNot(src.yielded.at(ref.Slot), "check_failed")
		cond := c.andConds(need.at(ref.Slot), failed, "skip_drop")
		c.withCondBranch(cond, "skip_free", func() {
			c.freeSymbolValue(slotAt(src.out, ref.Slot), "temp_free")
		}, nil)
	}
}

// dropInlineUnneeded releases each owned slot of src that unneeded names where
// the node built all slots together and the context did not need this slot.
func (c *Compiler) dropInlineUnneeded(unneeded []pir.OutcomeRef, src loweredSource, need slotMask) {
	for _, ref := range unneeded {
		if ref.Outcome != src.id {
			continue
		}
		if need.at(ref.Slot).IsNil() {
			continue
		}
		idle := c.builder.CreateNot(need.at(ref.Slot), "slot_idle")
		c.withCondBranch(idle, "unneeded", func() {
			c.freeSymbolValue(slotAt(src.out, ref.Slot), "unneeded_free")
		}, nil)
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

// dropBuiltSlots releases the slots of src that refs names, each where it was
// built: one branch when all slots share a built bit (a multi-output call or
// whole-node run), and one per slot where built varies by slot (a slotwise
// operator).
func (c *Compiler) dropBuiltSlots(refs []pir.OutcomeRef, src loweredSource, loadName string) {
	own := sourceSlots(src, nil)
	if !namesSlots(refs, src.id, own) {
		return
	}
	if bit, uniform := src.built.uniformBit(); uniform {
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
