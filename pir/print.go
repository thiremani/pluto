package pir

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/thiremani/pluto/ast"
)

// Render returns the deterministic text form of a plan (plan §12); the
// in-memory tree is authoritative and this text is never parsed back. A
// function body's plan sits one level in, under the header FuncHeader gives
// its body.
func (p *AssignPlan) Render(expanded bool) string {
	var b strings.Builder
	writeHead(&b, p.Head)
	index := p.Index()
	var drops ReleaseIndex
	if expanded {
		drops = p.ReleaseIndex()
	}
	p.writeNodes(&b, executeIndent, p.Execute, resolvedBySkip, expanded, index, drops)

	b.WriteString("\n    commit\n")
	for _, m := range p.Commit {
		fmt.Fprintf(&b, "        %s = %s", targetString(m.Target), refString(index, m.Outcome))
		if expanded {
			b.WriteString(p.transfersString(m, index))
		}
		if m.OnSkip != NoSkipPolicy {
			fmt.Fprintf(&b, " [on-skip=%s]", m.OnSkip)
		}
		b.WriteString("\n")
	}
	if expanded {
		p.writeReleaseBlock(&b, index)
	}

	return placed(b.String(), p.Func)
}

// Render returns a print plan's text: the invocation closes the execute
// region, and the expanded view marks each owned slot it takes with [move].
func (p *PrintPlan) Render(expanded bool) string {
	var b strings.Builder
	writeHead(&b, p.Head)
	for _, ev := range p.Evals {
		writeEval(&b, executeIndent, ev, resolvedBySkip, expanded)
	}
	fmt.Fprintf(&b, "        print %s\n", strings.Join(p.argStrings(expanded), ", "))

	return placed(b.String(), p.Func)
}

func (p *PrintPlan) argStrings(expanded bool) []string {
	var parts []string
	for _, arg := range p.Args {
		if arg.Literal != nil {
			parts = append(parts, renderPayload(arg.Literal))
			continue
		}
		for i, slot := range p.Evals[arg.Outcome].Slots {
			part := outcomeString(p.Evals[arg.Outcome], i)
			if expanded && slot.Ownership == Owned {
				part += " [" + Move.String() + "]"
			}
			parts = append(parts, part)
		}
	}
	return parts
}

// executeIndent is the level of an execute region's own lines. A selection
// that binds an outcome prints that on a line of its own, so its labels —
// first and fallback, last and next — sit one level further in and its sides
// two; the labels of a selection that binds none sit at its own level. A
// gate's region sits one level in from the gate.
const executeIndent = "        "

// level is one step of indentation.
const level = "    "

// resolver is what resolves a failure where a node sits (plan §9), which the
// plan's shape says and no node records: the fallback that follows the node's
// side of a first, or the commit, where the outcome skips.
type resolver int

const (
	resolvedBySkip resolver = iota
	resolvedByFallback
)

// writeNodes writes a region's nodes at indent; by is what resolves a failure
// in the region, and index holds p's nodes. In expanded mode, each inline drop
// in drops prints right after the node where it runs (plan §12). An align
// and an all build nothing, so they print no ownership word, and an all
// prints no type, having no value.
func (p *AssignPlan) writeNodes(b *strings.Builder, indent string, nodes []Node, by resolver, expanded bool, index NodeIndex, drops ReleaseIndex) {
	var children map[Node][]Node
	var sites map[Node]selectionSite
	if expanded {
		_, children, _, _ = regionChildren(nodes)
		sites = selectionSites(children, drops.Exit)
	}
	for _, node := range nodes {
		switch n := node.(type) {
		case *Eval:
			writeEval(b, indent, n, by, expanded)
		case *First, *Last:
			p.writeSelection(b, indent, selectionOf(n), by, expanded, index, drops)
		case *Check:
			fmt.Fprintf(b, "%s%s\n", indent, outcomeLine(n.Result, "check", n.Slots, spelledOperand(n.Expr, n.Selections), false, by, expanded))
		case *Align:
			fmt.Fprintf(b, "%s%%t%d = align %s %%t%d\n", indent, n.Result, typesString(n.Types), n.Source)
		case *All:
			fmt.Fprintf(b, "%s%%t%d = all %%t%d\n", indent, n.Result, n.Source)
		case *Gate:
			fmt.Fprintf(b, "%sgate %%t%d\n", indent, n.Cond)
			p.writeNodes(b, indent+level, n.Body, by, expanded, index, drops)
		}
		if expanded {
			writeNodeDrops(b, indent, node, children, sites, by, index, drops)
		}
	}
}

// writeNodeDrops prints the derived inline drops that run right after node in
// its region, whose selection tree children and sites give, as the lowering
// runs them: what node's own work releases (failed-check, unneeded-slot and
// tested drops), then the last-use drops of its non-taken owned selections,
// innermost first, then, where node may fail, for each reader its failure
// keeps from running, innermost first, the failure-exit drops of the earlier
// owned selections that reader leaves unread.
func writeNodeDrops(b *strings.Builder, indent string, node Node, children map[Node][]Node, sites map[Node]selectionSite, by resolver, index NodeIndex, drops ReleaseIndex) {
	id, binds := result(node)
	if !binds {
		return
	}
	direct := children[node]
	for _, slot := range drops.Skipped[id] {
		fmt.Fprintf(b, "%sdrop %s [on-%s]\n", indent, refString(index, OutcomeRef{Outcome: id, Slot: slot}), by)
	}
	for _, slot := range drops.Unneeded[id] {
		fmt.Fprintf(b, "%sdrop %s [unneeded]\n", indent, refString(index, OutcomeRef{Outcome: id, Slot: slot}))
	}
	for _, slot := range drops.Tested[id] {
		fmt.Fprintf(b, "%sdrop %s\n", indent, refString(index, OutcomeRef{Outcome: id, Slot: slot}))
	}
	for k := len(direct) - 1; k >= 0; k-- {
		for _, ref := range ownedSlots(direct[k]) {
			if drops.Read[ref] {
				fmt.Fprintf(b, "%sdrop %s\n", indent, refString(index, ref))
			}
		}
	}
	if out, isOutcome := node.(Outcome); !isOutcome || !out.MayFail() {
		return
	}
	for site, isSelection := sites[node]; isSelection; site, isSelection = sites[site.reader] {
		for _, ref := range site.exits {
			fmt.Fprintf(b, "%sdrop %s [on-%s]\n", indent, refString(index, ref), by)
		}
	}
}

// typesString lists types as a node's head spells them.
func typesString(types []Type) string {
	parts := make([]string, len(types))
	for i, t := range types {
		parts[i] = t.String()
	}
	return strings.Join(parts, ", ")
}

// writeHead writes what every plan opens with: its header, its source, and
// the line that opens its execute region. The source prints as the lines its
// file spells the statement with, one level in, so a literal that spans lines
// reads as it is laid out, with every character a reader cannot see still
// escaped. A node's operand stays one line, line breaks escaped with it
// (plan §12).
func writeHead(b *strings.Builder, head Head) {
	fmt.Fprintf(b, "%s\n", head.Label)
	b.WriteString("    source\n")
	for _, line := range strings.Split(logicalNewlines(head.Source), "\n") {
		if line == "" {
			b.WriteString("\n")
			continue
		}
		fmt.Fprintf(b, "        %s\n", escapeControls(line))
	}
	b.WriteString("\n    execute\n")
}

func writeEval(b *strings.Builder, indent string, ev *Eval, by resolver, expanded bool) {
	fmt.Fprintf(b, "%s%s\n", indent, outcomeLine(ev.Result, "eval", ev.Slots, spelledOperand(ev.Expr, ev.Selections), ev.Checked, by, expanded))
}

// outcomeLine is the line that binds the outcome of an eval or a check: the
// operation's word, each slot's type, the operand, and, where the operand
// is a checked access, what resolves a failed one.
func outcomeLine(id OutcomeID, word string, slots []Slot, expr ast.Expression, checked bool, by resolver, expanded bool) string {
	operand := renderPayload(expr)
	line := fmt.Sprintf("%%t%d = %s %s %s", id, word, slotsString(slots, operand, expanded), operand)
	if checked {
		line += fmt.Sprintf(" [on-oob=%s]", by)
	}
	return line
}

// spelledOperand is expr with each selection subtree spelled as the outcome of
// the node that computes it.
func spelledOperand(expr ast.Expression, sels []SelectionRef) ast.Expression {
	if len(sels) == 0 {
		return expr
	}
	outcomes := make(map[ast.Expression]OutcomeID, len(sels))
	for _, sel := range sels {
		outcomes[sel.Expr] = sel.Outcome
	}
	return spelledSelections(expr, outcomes)
}

// spelledSelections is expr with each subtree outcomes maps spelled as the
// outcome, an identifier no source can spell.
func spelledSelections(expr ast.Expression, outcomes map[ast.Expression]OutcomeID) ast.Expression {
	if id, isSelection := outcomes[expr]; isSelection {
		return &ast.Identifier{Value: fmt.Sprintf("%%t%d", id)}
	}
	return ast.RewriteExpr(expr, func(child ast.Expression) ast.Expression { return spelledSelections(child, outcomes) })
}

// selection is what a first and a last print alike: the outcome each binds,
// the word that names it, the word that labels each side after the first,
// whether that side resolves a failure of the one before it, the type of each
// slot of the whole selection, and its sides.
type selection struct {
	id      OutcomeID
	word    string
	clause  string
	catches bool
	types   []Type
	sides   [][]Node
}

// selectionOf is how node, a first or a last, prints and resolves.
func selectionOf(node Node) selection {
	if l, isLast := node.(*Last); isLast {
		return selection{id: l.Result, word: "last", clause: "next", types: l.Types, sides: l.Sides}
	}
	f := node.(*First)
	return selection{id: f.Result, word: "first", clause: "fallback", catches: true, types: f.Types, sides: f.Sides}
}

// sideResolver is what resolves a failure in side i: the side after it where
// the selection's sides catch, and otherwise by, which resolves a failure of
// the selection itself.
func (sel selection) sideResolver(i int, by resolver) resolver {
	if sel.catches && i < len(sel.sides)-1 {
		return resolvedByFallback
	}
	return by
}

// writeSelection writes a first or a last: the line that binds its outcome
// where it binds one, then the head line naming the selection and its slots'
// types where it has a value, each side's nodes one level further in, and the
// clause word before every side after the first. A selection that binds no
// outcome prints its head where the outcome line would have gone, so its sides
// stay one level in from it. by is what resolves a failure of the selection.
func (p *AssignPlan) writeSelection(b *strings.Builder, indent string, sel selection, by resolver, expanded bool, index NodeIndex, drops ReleaseIndex) {
	head := indent
	if sel.id != NoOutcome {
		fmt.Fprintf(b, "%s%%t%d =\n", indent, sel.id)
		head = indent + level
	}

	line := head + sel.word
	if HasValue(sel.types) {
		line += " " + typesString(sel.types)
	}
	fmt.Fprintf(b, "%s\n", line)
	for i, side := range sel.sides {
		if i > 0 {
			fmt.Fprintf(b, "%s%s\n", head, sel.clause)
		}
		p.writeNodes(b, head+level, side, sel.sideResolver(i, by), expanded, index, drops)
	}
}

// placed returns a plan's text at its level: one level in for a plan of the
// function body fn names, unchanged at the script root.
func placed(text, fn string) string {
	if fn == "" {
		return text
	}
	return indent(text)
}

// FuncHeader is the line that opens a function body's plans; fn is the
// specialization's display signature.
func FuncHeader(fn string) string {
	return "function " + fn + "\n"
}

// indent moves every line one level in but the empty ones, which separate a
// plan's sections: a line of spaces belongs to a multi-line source and keeps
// its own indentation.
func indent(text string) string {
	lines := strings.SplitAfter(text, "\n")
	for i, line := range lines {
		if line != "" && line != "\n" {
			lines[i] = "    " + line
		}
	}
	return strings.Join(lines, "")
}

// renderPayload renders an eval operand on one line: the ast's own spelling
// minus the pair an operator root wraps itself in, with control characters
// escaped, both those inside a string literal and the line breaks of a
// block-layout literal. Any node the router does not admit is an ICE, so
// widening the router means admitting its kind and golden here.
func renderPayload(expr ast.Expression) string {
	checkRenderable(expr)
	s := expr.String()
	switch expr.(type) {
	case *ast.InfixExpression, *ast.PrefixExpression:
		s = s[1 : len(s)-1]
	}
	return escapeControls(s)
}

// logicalNewlines rewrites every line terminator Pluto counts as one — LF,
// CRLF and CR alike, as lexer.LogicalRune reads them — to LF, so a terminator
// reads the same however a file spells it and never collides with the `\r` an
// escape in the source asks for.
func logicalNewlines(s string) string {
	if !strings.ContainsRune(s, '\r') {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// escapeControls spells out what a reader would not otherwise see, so that an
// operand stays on one physical line, a source line keeps its own, and two
// statements that differ never render alike: a line terminator, a tab, and
// every rune Unicode calls unprintable, the format and separator characters
// among them.
func escapeControls(s string) string {
	var b strings.Builder
	for _, r := range logicalNewlines(s) {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x80:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r > 0xffff:
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

func checkRenderable(expr ast.Expression) {
	switch expr.(type) {
	case *ast.Identifier, *ast.IntegerLiteral, *ast.FloatLiteral, *ast.StringLiteral,
		*ast.InfixExpression, *ast.PrefixExpression, *ast.RangeLiteral, *ast.DotExpression,
		*ast.CallExpression, *ast.ArrayLiteral, *ast.ArrayRangeExpression:
	default:
		panic(fmt.Sprintf("pir: no renderer for %T", expr))
	}
	for _, child := range ast.ExprChildren(expr) {
		checkRenderable(child)
	}
}

// slotsString lists each slot's type. The expanded view puts a slot's
// ownership before its type, so the word sits beside the slot it describes;
// an unmanaged slot carries no obligation and prints its type alone.
func slotsString(slots []Slot, operand string, expanded bool) string {
	parts := make([]string, len(slots))
	for i, slot := range slots {
		parts[i] = slot.Type.String()
		if expanded {
			parts[i] = ownershipWord(slot, operand) + parts[i]
		}
	}
	return strings.Join(parts, ", ")
}

// ownershipWord spells a slot's ownership, a fact about the slot and no part
// of its type. A borrow names its owner unless the operand already is that
// name.
func ownershipWord(slot Slot, operand string) string {
	switch slot.Ownership {
	case Owned:
		return "owned "
	case Borrowed:
		if operand == slot.Owner {
			return "borrowed "
		}
		return "borrowed(" + slot.Owner + ") "
	}
	return ""
}

func (t Transfer) String() string {
	switch t {
	case Store:
		return "store"
	case Move:
		return "move"
	case Copy:
		return "copy"
	}
	return fmt.Sprintf("transfer(%d)", int(t))
}

// targetString spells a mapping's target: `_` for a discard, the name for a
// local, and the name after `output` for a function output.
func targetString(t Target) string {
	switch t.Kind {
	case DiscardTarget:
		return "_"
	case OutputTarget:
		return "output " + t.Name
	}
	return t.Name
}

// outcomeString names slot i of ev's outcome; a slot selector follows only
// where the outcome has several.
func outcomeString(ev *Eval, i int) string {
	if len(ev.Slots) > 1 {
		return fmt.Sprintf("%%t%d#%d", ev.Result, i)
	}
	return fmt.Sprintf("%%t%d", ev.Result)
}

// refString names what ref refers to: a slot of the node index holds for its
// outcome, with a slot selector where that outcome has several.
func refString(index NodeIndex, ref OutcomeRef) string {
	if SlotCount(index[ref.Outcome]) > 1 {
		return fmt.Sprintf("%%t%d#%d", ref.Outcome, ref.Slot)
	}
	return fmt.Sprintf("%%t%d", ref.Outcome)
}

// transfersString spells how a mapping's target acquires its value: one word
// where every eval that can supply it agrees, nothing for a plain store, and
// otherwise a word for each, beside the eval it applies to.
func (p *AssignPlan) transfersString(m Mapping, index NodeIndex) string {
	if len(slices.Compact(slices.Clone(m.Transfers))) == 1 {
		if m.Transfers[0] == Store {
			return ""
		}
		return fmt.Sprintf(" [%s]", m.Transfers[0])
	}

	var b strings.Builder
	for i, src := range p.sources(m.Outcome) {
		fmt.Fprintf(&b, " [%s %s]", m.Transfers[i], refString(index, src.ref))
	}
	return b.String()
}

func (by resolver) String() string {
	if by == resolvedByFallback {
		return "fallback"
	}
	return "skip"
}

func (policy SkipPolicy) String() string {
	switch policy {
	case NoSkipPolicy:
		return "none"
	case KeepOnSkip:
		return "keep"
	case ZeroOnSkip:
		return "zero"
	}
	return fmt.Sprintf("skip-policy(%d)", int(policy))
}

// writeReleaseBlock writes the commit-decided releases after commit (plan §12):
// discarded owned outcomes and replaced targets' old values.
func (p *AssignPlan) writeReleaseBlock(b *strings.Builder, index NodeIndex) {
	if len(p.Discarded) == 0 && len(p.Replaced) == 0 {
		return
	}
	b.WriteString("\n    release\n")
	for _, ref := range p.Discarded {
		fmt.Fprintf(b, "        drop %s\n", refString(index, ref))
	}
	for _, name := range p.Replaced {
		fmt.Fprintf(b, "        drop %s [old]\n", name)
	}
}
