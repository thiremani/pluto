package compiler

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/lexer"
	"github.com/thiremani/pluto/parser"
	"github.com/thiremani/pluto/pir"
	"tinygo.org/x/go-llvm"
)

// compileScript runs the full script pipeline.
func compileScript(t *testing.T, ctx llvm.Context, name, code, script string) *ScriptCompiler {
	t.Helper()
	cc := NewCodeCompiler(ctx, name, "", mustParseCode(t, code))
	require.Empty(t, cc.Compile())
	sc := NewScriptCompiler(ctx, name, mustParseScript(t, script), cc)
	if code != "" {
		linkCodeModuleForTest(t, ctx, sc.Compiler.Module, cc.Compiler.Module)
	}
	require.Empty(t, sc.Compile())
	return sc
}

// compileScriptPlans returns the script root's assignment plans, in source
// order.
func compileScriptPlans(t *testing.T, ctx llvm.Context, name, code, script string) []*pir.AssignPlan {
	t.Helper()
	return assignPlans(compileScript(t, ctx, name, code, script).Compiler.Plans[0])
}

func assignPlans(plans []pir.Plan) []*pir.AssignPlan {
	var assigns []*pir.AssignPlan
	for _, p := range plans {
		if assign, isAssign := p.(*pir.AssignPlan); isAssign {
			assigns = append(assigns, assign)
		}
	}
	return assigns
}

func planLabels[P pir.Plan](plans []P) []string {
	labels := make([]string, len(plans))
	for i, p := range plans {
		labels[i] = p.Heading().Label
	}
	return labels
}

// planOwner names a plan by the function it belongs to, empty at the script
// root, and by its label.
type planOwner struct {
	Func  string
	Label string
}

func planOwners(plans []pir.Plan) []planOwner {
	owners := make([]planOwner, len(plans))
	for i, p := range plans {
		owners[i] = planOwner{Func: p.Heading().Func, Label: p.Heading().Label}
	}
	return owners
}

// Plan §6 (simultaneous commit, swap) and §12 (text form).
func TestPlanGolden(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planGolden", "", `a = 5
b = a + 2 * 3
a, b = b, a
_ = 7
r = 0:10:2
s = r
a, b
s`)

	require.Equal(t, []string{"assign a", "assign b", "assign a, b", "assign _", "assign r", "assign s"}, planLabels(plans))

	require.Equal(t, `assign a, b
    source
        a, b = b, a

    execute
        %t0 = eval I64 b
        %t1 = eval I64 a

    commit
        a = %t0
        b = %t1
`, plans[2].Render(false))

	require.Equal(t, `assign b
    source
        b = a + 2 * 3

    execute
        %t0 = eval I64 a + (2 * 3)

    commit
        b = %t0
`, plans[1].Render(true))

	require.Equal(t, `assign _
    source
        _ = 7

    execute
        %t0 = eval I64 7

    commit
        _ = %t0
`, plans[3].Render(false))

	require.Equal(t, `assign r
    source
        r = 0:10:2

    execute
        %t0 = eval I64:I64:I64 0:10:2

    commit
        r = %t0
`, plans[4].Render(false))

	require.Equal(t, `assign s
    source
        s = r

    execute
        %t0 = eval I64:I64:I64 r

    commit
        s = %t0
`, plans[5].Render(false))
}

// TestPlanRouterRejections pins the capability boundary. A statement keeps its
// legacy lowering where it holds a range, a condition or an index read in a
// cell or a call argument, an array comparison, one owned slot that several
// repeat, or a string or an array that an operator makes from a condition.
// Everything else here plans: a condition as a value, a gate, a side of an &&
// or an ||, or under a number's operators, ordinary heap values, and calls.
func TestPlanRouterRejections(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planRejections", `c = Twice(a)
    c = a * 2

lo, hi = Both(a)
    lo = a
    hi = a + 1

s = MkStr(a)
    s = "s-a"

p, q = PairS(a)
    p = MkStr(a)
    q = MkStr(a + 1)

m, k = Mix(a)
    m = [a a + 1]
    k = a
`, `x = 5
g = x > 2 13
ga = x > 2 && x < 9 13
gc = x > 2 < 9 13
gp, gs = Both(x) > Both(0) 13, 14
gm = x > 2 && Both(x) > Both(0) 13
la = x > 2 && 10
ln = x > 2 && (x > 3 && 10)
lb = x > 2 && x < 9
lc = x > 2 < 9 && 10
ld, le = x > 2 && Both(x)
y = 0
y = x > 2
s = "hi"
sg = s
sh = s ⊕ "!"
shc = sh
arr = [1 2]
ws = ["a" "b"]
z = arr[0]
zc = [arr[0]]
q = 0:3
w = q + 1
lr = x > 2 && q > 1
_ = 0:3
d = Twice(x)
dq = Twice(q)
dz = Twice(arr[0])
dc = Twice(x > 2)
m = [
    1 2
    3 4
]
tbl = [
  : Name Score
    "Ada" 1
]
rc = [q]
cc = [x > 2]
f = arr[9] || 1
fo = (arr[9] || 1) + 1
fc = [arr[9] || 1]
fd = Twice(arr[9] || 1)
fx = x > 9 || arr[9] || 1
fa = x > 2 && 10 || 7
fq = x > 2 < 9 && 10 || 7
fg = x > 2 || x < 9 13
fl = (x > 9 || x > 0) && 7
fh = x > 2 < 9 || x < 0 13
fk = x > 2 && (x > 9 < 20 || x > 0)
fm, fn = arr[9] || Both(x)
rg = arr[0] 13
ra = arr[9] && 10
rm, rn = (arr[0] + Both(x)) && 10
mk, ml = Mix(x) > Mix(1)
ro, rp = PairS(x) > PairS(1) || MkStr(x)
bo, bp = PairS(x) > PairS(1) || sh
vo, vp = PairS(x) > PairS(1) || (MkStr(x) > "a" && sh)
hl, hm = MkStr(x) > PairS(1)
wo, wp = PairS(x) > PairS(1) || ws[1]
wl, wm = ws[1] > PairS(1)
wa, wb = PairS(x) > PairS(1) && ws[1]
wc, wd = PairS(x) > PairS(1) || (ws[1] > "a")
io, iz = Both(x > 2 || 7) > Both(1)
op, oq = (Both(1) > Both(x)) + (x > -99)
nc, nd = Both(x) > (x > 9 || Both(1))
nh = "a" < (s > "z" || sh)
no = MkStr(x) > (s > "z" || "b")
na = MkStr(x) > (x > 9 && "b")
nb = MkStr(x) > ((arr[0] + 1) && "b")
nn = ((x > 9) + 1) > 0
nl = MkStr(x) > (s > "a")
hv = (x > 9 && "a") ⊕ "b"
hc = ((x > 9 && "a") ⊕ "b") > "a"
hs = ((x > 9 && "a") ⊕ "b") && 7
hf = s > "z" || ((x > 9 && "a") ⊕ "b")
g, ga, gc, gp, gs, gm, la, ln, lb, lc, ld, le, y, sg, shc, z, zc, w, lr, d, dq, dz, dc, m, tbl, rc, cc, f, fo, fc, fd, fx, fa, fq, fg, fl, fh, fk, fm, fn, rg, ra, rm, rn, mk, ml, ro, rp, bo, bp, vo, vp, hl, hm, wo, wp, wl, wm, wa, wb, wc, wd, io, iz, op, oq, nc, nd, nh, no, na, nb, nn, nl, hv, hc, hs, hf`)

	// A mask, a repeated side or left operand of one owned slot, and a
	// condition in a call argument stay legacy; a repeated side or left operand
	// whose value is borrowed, a named array's string element among them,
	// plans, whatever it only tests. A condition under an operator plans as one
	// of its node's selections, an && as those the node takes from it, unless
	// it supplies a heap value or the node holds one.
	require.Equal(t, []string{"assign x", "assign g", "assign ga", "assign gc", "assign gp, gs", "assign gm", "assign la", "assign ln", "assign lb", "assign lc", "assign ld, le", "assign y", "assign y", "assign s", "assign sg", "assign sh", "assign shc", "assign arr", "assign ws", "assign z", "assign q", "assign _", "assign d", "assign m", "assign tbl", "assign f", "assign fo", "assign fx", "assign fa", "assign fq", "assign fg", "assign fl", "assign fh", "assign fk", "assign fm, fn", "assign rg", "assign ra", "assign rm, rn", "assign bo, bp", "assign vo, vp", "assign wo, wp", "assign wl, wm", "assign wa, wb", "assign wc, wd", "assign op, oq", "assign nc, nd", "assign nn"}, planLabels(plans))
}

func TestPlanValueTypeSupported(t *testing.T) {
	require.True(t, planValueTypeSupported(I64))
	require.True(t, planValueTypeSupported(F64))
	require.True(t, planValueTypeSupported(Range{Iter: I64}))
	require.True(t, planValueTypeSupported(StrG{}))
	require.True(t, planValueTypeSupported(StrH{}))
	require.True(t, planValueTypeSupported(Array{ElemType: I64, Rank: 1}))
	require.True(t, planValueTypeSupported(Table{Columns: []TableColumn{{Name: "Score", ElemType: I64}}}))
	require.False(t, planValueTypeSupported(Array{ElemType: Unresolved{}, Rank: 1}))
	require.False(t, planValueTypeSupported(ArrayRange{Array: Array{ElemType: I64, Rank: 1}, Range: Range{Iter: I64}}))
	require.False(t, planValueTypeSupported(Func{}))
	require.True(t, planValueTypesSupported([]Type{I64, StrH{}}))
	require.False(t, planValueTypesSupported([]Type{I64, Func{}}))
}

// TestPlanRouterRestoresRootAfterCall: the call plans, the body it compiles
// plans apart from the script's statements, and the assignment after the call
// pins that lazy specialization compilation restores FuncNameMangled to the
// root key (bindingSlotType relies on it).
func TestPlanRouterRestoresRootAfterCall(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc := compileScript(t, ctx, "planScriptRoot", `c = addOne(a)
    t = a + 1
    c = t * 1
`, `seed = 2
res = addOne(seed)
after = seed + 1
res, after`)

	require.Equal(t, []string{"assign seed", "assign res", "assign after", "print"}, planLabels(sc.Compiler.Plans[0]))
	require.Equal(t, []planOwner{
		{Label: "assign seed"}, {Label: "assign res"}, {Label: "assign after"}, {Label: "print"},
		{Func: "I64 = addOne(I64)", Label: "assign t"},
		{Func: "I64 = addOne(I64)", Label: "assign c"},
	}, planOwners(slices.Concat(sc.Compiler.Plans...)))
}

func TestPlanRouterFreshVsExistingTargets(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	// The gated statement moves x to memory; the plain assignment after it
	// must still plan.
	plans := compileScriptPlans(t, ctx, "planPromoted", "", `x = 1
x = x > 0 5
x = x + 1
x`)

	require.Equal(t, []string{"assign x", "assign x", "assign x"}, planLabels(plans))
}

// TestInvalidPlanPanicsBeforeLowering drives the production
// build -> validate -> panic wiring: corrupting the solver's binding type is
// builder drift entering through the exact facts the builder reads. The
// panic must fire before the plan is recorded, its target installed, or any
// following statement compiled.
func TestInvalidPlanPanicsBeforeLowering(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "planInvalid", "", ast.NewCode())
	require.Empty(t, cc.Compile())
	sc := NewScriptCompiler(ctx, "planInvalid", mustParseScript(t, "v = 1\nu = v + 1\nu"), cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Empty(t, ts.Errors)

	sc.Script.Root.Vars["v"] = F64
	sc.Compiler.addMain()

	defer func() {
		r := recover()
		require.NotNil(t, r, "invalid plan must panic")
		require.Contains(t, fmt.Sprint(r), `internal: invalid plan for "v = 1"`)
		require.Empty(t, slices.Concat(sc.Compiler.Plans...))
		_, vBound := Get(sc.Compiler.Scopes, "v")
		require.False(t, vBound)
		_, uBound := Get(sc.Compiler.Scopes, "u")
		require.False(t, uBound)
	}()
	sc.compileStatements()
	t.Fatal("compileStatements returned normally")
}

// TestInvalidPrintPlanPanicsBeforeLowering drives the same wiring for a
// print: an argument whose solved facts lost their output types builds an
// eval with no slots. The panic must fire before the plan is recorded.
func TestInvalidPrintPlanPanicsBeforeLowering(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	program := mustParseScript(t, "v = 1\nv")
	cc := NewCodeCompiler(ctx, "printInvalid", "", ast.NewCode())
	require.Empty(t, cc.Compile())
	sc := NewScriptCompiler(ctx, "printInvalid", program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Empty(t, ts.Errors)

	arg := program.Statements[1].(*ast.PrintStatement).Expression.Arguments[0]
	sc.Compiler.ExprCache[key(sc.ScriptMangled, arg)].OutTypes = nil
	sc.Compiler.addMain()

	defer func() {
		r := recover()
		require.NotNil(t, r, "invalid plan must panic")
		require.Contains(t, fmt.Sprint(r), `internal: invalid plan for "v"`)
		require.Equal(t, []string{"assign v"}, planLabels(slices.Concat(sc.Compiler.Plans...)))
	}()
	sc.compileStatements()
	t.Fatal("compileStatements returned normally")
}

func TestPlanEvalReferencesSolvedAST(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	program := mustParseScript(t, "v = 1 + 2\nv")
	cc := NewCodeCompiler(ctx, "planAST", "", ast.NewCode())
	require.Empty(t, cc.Compile())
	sc := NewScriptCompiler(ctx, "planAST", program, cc)
	require.Empty(t, sc.Compile())

	plans := assignPlans(sc.Compiler.Plans[0])
	require.Len(t, plans, 1)
	stmt := program.Statements[0].(*ast.LetStatement)
	require.Same(t, stmt.Value[0], plans[0].Execute[0].(*pir.Eval).Expr)
	require.Equal(t, I64, plans[0].Commit[0].Target.Type)
}

// Plan §6 (discard target) and §12: a discarded bare Range descriptor is an
// unmanaged outcome with no release obligation, so it plans like a scalar.
func TestPlanGoldenRangeDiscard(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planRangeDiscard", "", "_ = 0:3")
	require.Equal(t, []string{"assign _"}, planLabels(plans))
	require.Equal(t, `assign _
    source
        _ = 0:3

    execute
        %t0 = eval I64:I64:I64 0:3

    commit
        _ = %t0
`, plans[0].Render(false))
}

// Plan §12: plan labels and bindings are Pluto identifiers, Unicode included.
func TestPlanGoldenUnicode(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planUnicode", "", "π = 3.14\nτ = π\nτ")
	require.Equal(t, []string{"assign π", "assign τ"}, planLabels(plans))
	require.Equal(t, `assign π
    source
        π = 3.14

    execute
        %t0 = eval F64 3.14

    commit
        π = %t0
`, plans[0].Render(false))
	require.Equal(t, `assign τ
    source
        τ = π

    execute
        %t0 = eval F64 π

    commit
        τ = %t0
`, plans[1].Render(false))
}

// Plan §12: a payload drops its outermost parentheses; a prefix stays bare.
func TestPlanGoldenPrefix(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planPrefix", "", "a = 1\nn = -a\nn")
	require.Equal(t, []string{"assign a", "assign n"}, planLabels(plans))
	require.Equal(t, `assign n
    source
        n = -a

    execute
        %t0 = eval I64 -a

    commit
        n = %t0
`, plans[1].Render(false))
}

// Plan §12: source bindings render bare, so a binding named t0 stays distinct
// from temporary %t0, and a binding named discard from the _ sink.
func TestPlanGoldenBareBindings(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planBare", "", "t0 = 1\nx = t0\ndiscard = 2\n_ = 3\nx, discard")
	require.Equal(t, []string{"assign t0", "assign x", "assign discard", "assign _"}, planLabels(plans))
	require.Equal(t, `assign x
    source
        x = t0

    execute
        %t0 = eval I64 t0

    commit
        x = %t0
`, plans[1].Render(false))
	require.Equal(t, `assign t0
    source
        t0 = 1

    execute
        %t0 = eval I64 1

    commit
        t0 = %t0
`, plans[0].Render(false))
	require.Equal(t, `assign discard
    source
        discard = 2

    execute
        %t0 = eval I64 2

    commit
        discard = %t0
`, plans[2].Render(false))
	require.Equal(t, `assign _
    source
        _ = 3

    execute
        %t0 = eval I64 3

    commit
        _ = %t0
`, plans[3].Render(false))
}

// Plan §6, §8, §17: a heap swap is two moved borrows — zero copies, zero
// releases — while the fresh bindings before it move their owned outcomes.
func TestPlanGoldenHeapSwap(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planHeapSwap", "", `h1 = "foo" ⊕ "bar"
h2 = "baz" ⊕ "qux"
h1, h2 = h2, h1
h1, h2`)
	require.Equal(t, []string{"assign h1", "assign h2", "assign h1, h2"}, planLabels(plans))
	require.Equal(t, `assign h1
    source
        h1 = "foo" ⊕ "bar"

    execute
        %t0 = eval owned Str "foo" ⊕ "bar"

    commit
        h1 = %t0 [move]
`, plans[0].Render(true))
	require.Equal(t, `assign h1, h2
    source
        h1, h2 = h2, h1

    execute
        %t0 = eval borrowed Str h2
        %t1 = eval borrowed Str h1

    commit
        h1 = %t0 [move]
        h2 = %t1 [move]
`, plans[2].Render(true))
}

// Plan §8: an element read of a swapped array copies and takes nothing, so
// both whole borrows still move and the statement releases nothing: the copy
// reads a's old array, which b holds by then.
func TestPlanGoldenSwapBesideElement(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planSwapBesideElement", "", `a = ["red" "rose"]
b = ["blue" "bell"]
a, b, s = b, a, a[0]
a, b
b = ["new"]
s, b`)
	require.Equal(t, []string{"assign a", "assign b", "assign a, b, s", "assign b"}, planLabels(plans))
	require.Equal(t, `assign a, b, s
    source
        a, b, s = b, a, a[0]

    execute
        %t0 = eval borrowed [Str] b
        %t1 = eval borrowed [Str] a
        %t2 = eval borrowed Str a[0] [on-oob=skip]

    commit
        a = %t0 [move]
        b = %t1 [move]
        s = %t2 [copy] [on-skip=zero]
`, plans[2].Render(true))
}

// Plan §8, §17: one owned source feeding two targets is taken once and
// copied once, and the target whose old value nothing took releases it.
func TestPlanGoldenDuplicateSource(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planDupSource", "", `d1 = "dup" ⊕ "test"
d2 = "other" ⊕ "!"
d1, d2
d1, d2 = d1, d1
d1, d2`)
	require.Equal(t, `assign d1, d2
    source
        d1, d2 = d1, d1

    execute
        %t0 = eval borrowed Str d1
        %t1 = eval borrowed Str d1

    commit
        d1 = %t0 [move]
        d2 = %t1 [copy]

    release
        drop d2 [replaced]
`, plans[2].Render(true))
}

// Plan §6, §8: replacing an owned value moves the outcome and releases the
// old value after the mapping; a discarded owned outcome is released, a
// discarded borrow is not; a mixed group shows move, transfer, and release
// together.
func TestPlanGoldenReplaceAndDiscard(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planReplace", "", `x = "a" ⊕ "b"
x = x ⊕ "!"
_ = x ⊕ "?"
_ = x
y = "c" ⊕ "d"
x, y = y ⊕ "!", x
x, y`)
	require.Equal(t, []string{"assign x", "assign x", "assign _", "assign _", "assign y", "assign x, y"}, planLabels(plans))
	require.Equal(t, `assign x
    source
        x = x ⊕ "!"

    execute
        %t0 = eval owned Str x ⊕ "!"

    commit
        x = %t0 [move]

    release
        drop x [replaced]
`, plans[1].Render(true))
	require.Equal(t, `assign _
    source
        _ = x ⊕ "?"

    execute
        %t0 = eval owned Str x ⊕ "?"

    commit
        _ = %t0

    release
        drop %t0
`, plans[2].Render(true))
	require.Equal(t, `assign _
    source
        _ = x

    execute
        %t0 = eval borrowed Str x

    commit
        _ = %t0
`, plans[3].Render(true))
	require.Equal(t, `assign x, y
    source
        x, y = y ⊕ "!", x

    execute
        %t0 = eval owned Str y ⊕ "!"
        %t1 = eval borrowed Str x

    commit
        x = %t0 [move]
        y = %t1 [move]

    release
        drop y [replaced]
`, plans[5].Render(true))
}

// Plan §8, §12: a static string into a heap-string binding is copied into an
// owned heap string, which the directional compatibility relation admits
// though both flavours display as Str; a binding that only ever holds static
// strings owns nothing and stores plainly.
func TestPlanGoldenStaticIntoHeap(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planStaticIntoHeap", "", `s = "hi"
s = s ⊕ "!"
g = "static"
t = g
s, t`)
	require.Equal(t, []string{"assign s", "assign s", "assign g", "assign t"}, planLabels(plans))
	require.Equal(t, `assign s
    source
        s = "hi"

    execute
        %t0 = eval Str "hi"

    commit
        s = %t0 [copy]
`, plans[0].Render(true))
	require.Equal(t, `assign t
    source
        t = g

    execute
        %t0 = eval Str g

    commit
        t = %t0
`, plans[3].Render(true))
}

// Plan §8, §12: inline array literals are owned outcomes, an array read is
// a borrow that copies, and an empty-literal reset is an unmanaged value
// copied into the owning binding — the second case the directional
// relation exists for.
func TestPlanGoldenArrays(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planArrays", "", `arr1 = [1 2 3]
arr2 = arr1
arr1, arr2
arr2 = [4 5 6]
arr1 = []0
arr1, arr2`)
	require.Equal(t, []string{"assign arr1", "assign arr2", "assign arr2", "assign arr1"}, planLabels(plans))
	require.Equal(t, `assign arr1
    source
        arr1 = [1 2 3]

    execute
        %t0 = eval owned [I64] [1 2 3]

    commit
        arr1 = %t0 [move]
`, plans[0].Render(true))
	require.Equal(t, `assign arr2
    source
        arr2 = arr1

    execute
        %t0 = eval borrowed [I64] arr1

    commit
        arr2 = %t0 [copy]
`, plans[1].Render(true))
	require.Equal(t, `assign arr2
    source
        arr2 = [4 5 6]

    execute
        %t0 = eval owned [I64] [4 5 6]

    commit
        arr2 = %t0 [move]

    release
        drop arr2 [replaced]
`, plans[2].Render(true))
	require.Equal(t, `assign arr1
    source
        arr1 = []0

    execute
        %t0 = eval owned [I64] []0

    commit
        arr1 = %t0 [move]

    release
        drop arr1 [replaced]
`, plans[3].Render(true))
}

// Plan §16 Step 4, §17: a struct field read (matrix row 2b) and a struct
// value copy (35b) are unmanaged; a table column read (36g) and a table
// value copy (36b) are borrows. The table literal (36) is a block-layout
// literal: its operand is the source spelling with each line break escaped
// (plan §12), and its value an owned outcome that moves.
func TestPlanGoldenStructAndTable(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planStructTable", `p = Person
  : name age
    "Tejas" 35
`, `n = p.name
a = p.age
s2 = p
scores = [
  : Name Score
    "Ada" 10
]
col = scores.Score
t2 = scores
n, a, s2.age, col, t2`)
	require.Equal(t, []string{"assign n", "assign a", "assign s2", "assign scores", "assign col", "assign t2"}, planLabels(plans))
	require.Equal(t, `assign n
    source
        n = p.name

    execute
        %t0 = eval Str p.name

    commit
        n = %t0
`, plans[0].Render(true))
	require.Equal(t, `assign s2
    source
        s2 = p

    execute
        %t0 = eval Person{name:Str age:I64} p

    commit
        s2 = %t0
`, plans[2].Render(true))
	require.Equal(t, `assign scores
    source
        scores = [
          : Name Score
            "Ada" 10
        ]

    execute
        %t0 = eval owned Table[Name:Str Score:I64] [\n  : Name Score\n    "Ada" 10\n]

    commit
        scores = %t0 [move]
`, plans[3].Render(true))
	require.Equal(t, `assign col
    source
        col = scores.Score

    execute
        %t0 = eval borrowed [I64] scores.Score

    commit
        col = %t0 [copy]
`, plans[4].Render(true))
	require.Equal(t, `assign t2
    source
        t2 = scores

    execute
        %t0 = eval borrowed Table[Name:Str Score:I64] scores

    commit
        t2 = %t0 [copy]
`, plans[5].Render(true))
}

// Plan §8: ownership is read from a binding's effective storage, not the
// solver's flow-typed read. text solves as a static string after
// `text = "old"` but stores a materialized heap copy, so its read borrows.
// other takes text's heap buffer by transfer and is declared heap like text,
// so replacing it copies the literal and releases the held value. pir's
// TestElaborate pins a target declared static that holds heap.
func TestPlanGoldenEffectiveStorage(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planEffective", "", `text = "old"
text, other = text ⊕ "!", text
copy = other
other = "new"
copy, other, text`)
	require.Equal(t, []string{"assign text", "assign text, other", "assign copy", "assign other"}, planLabels(plans))
	require.Equal(t, `assign text, other
    source
        text, other = text ⊕ "!", text

    execute
        %t0 = eval owned Str text ⊕ "!"
        %t1 = eval borrowed Str text

    commit
        text = %t0 [move]
        other = %t1 [move]
`, plans[1].Render(true))
	require.Equal(t, `assign copy
    source
        copy = other

    execute
        %t0 = eval borrowed Str other

    commit
        copy = %t0 [copy]
`, plans[2].Render(true))
	require.Equal(t, `assign other
    source
        other = "new"

    execute
        %t0 = eval Str "new"

    commit
        other = %t0 [copy]

    release
        drop other [replaced]
`, plans[3].Render(true))
	require.True(t, plans[3].Commit[0].Target.TypeOwnsHeap)
	require.True(t, plans[3].Commit[0].Target.HoldsHeap)
}

// Plan §12: a multiline string literal is one eval operand on one line, its
// control characters escaped, while the source prints the statement's own
// lines, so the two spellings of one string sit together.
func TestPlanGoldenMultilineString(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planMultiline", "", "s = \"line one\nline two\"\ns")
	require.Equal(t, `assign s
    source
        s = "line one
        line two"

    execute
        %t0 = eval Str "line one\nline two"

    commit
        s = %t0
`, plans[0].Render(false))
}

// Plan §16 Step 4: a column read off a copy of a typed empty table plans like
// one off the full table, since the copy's read type is its storage.
func TestPlanGoldenTypedEmptyTableReceiver(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planTypedEmptyReceiver", "", `scores = [
  : Name Value
    "Ada" 10
]
headerOnly = [
  : Name("") Value(0)
]
taken = headerOnly
headerOnly = scores
col = taken.Value
direct = scores.Value
col, direct, taken, headerOnly`)
	require.Equal(t, []string{"assign scores", "assign headerOnly", "assign taken", "assign headerOnly", "assign col", "assign direct"}, planLabels(plans))
	require.Equal(t, `assign col
    source
        col = taken.Value

    execute
        %t0 = eval borrowed [I64] taken.Value

    commit
        col = %t0 [copy]
`, plans[4].Render(true))
}

// Plan §5, §6, §16 Step 4: a call stays inside its eval, alone or under an
// operator, and may read the target it commits to (matrix row 6). A
// multi-output call is one eval with a slot per output, owned when its type
// holds heap state (6b); each mapping names its outcome and slot, and a
// discarded owned slot is released (3, 5c). A struct or static string
// output is unmanaged (35d).
func TestPlanGoldenCalls(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planCalls", `p = Person
  : name age
    "Tejas" 35

c = Twice(a)
    c = a * 2

s1, s2 = twoStr(left, right)
    s1, s2 = left ⊕ "L", right ⊕ "R"

out, tag = Copy(current)
    out = current
    tag = out.name
`, `d = 5
d = Twice(d) + 1
l, r = twoStr("a", "b")
l, _, n = twoStr(l, r), 9
copied, tag = Copy(p)
d, l, r, n, copied.age, tag`)
	require.Equal(t, []string{"assign d", "assign d", "assign l, r", "assign l, _, n", "assign copied, tag"}, planLabels(plans))
	require.Equal(t, `assign d
    source
        d = Twice(d) + 1

    execute
        %t0 = eval I64 Twice(d) + 1

    commit
        d = %t0
`, plans[1].Render(true))
	require.Equal(t, `assign l, r
    source
        l, r = twoStr("a", "b")

    execute
        %t0 = eval owned Str, owned Str twoStr("a", "b")

    commit
        l = %t0#0 [move]
        r = %t0#1 [move]
`, plans[2].Render(true))
	require.Equal(t, `assign l, _, n
    source
        l, _, n = twoStr(l, r), 9

    execute
        %t0 = eval owned Str, owned Str twoStr(l, r)
        %t1 = eval I64 9

    commit
        l = %t0#0 [move]
        _ = %t0#1
        n = %t1

    release
        drop %t0#1
        drop l [replaced]
`, plans[3].Render(true))
	require.Equal(t, `assign copied, tag
    source
        copied, tag = Copy(p)

    execute
        %t0 = eval Person{name:Str age:I64}, Str Copy(p)

    commit
        copied = %t0#0
        tag = %t0#1
`, plans[4].Render(true))
}

// Matrix rows 14 and 14i: the body of a function without a range parameter
// plans. The script's plans are emitted first, then each specialization's in
// first-lowered order, so Outer's body precedes the Inner it calls. A gated
// body statement plans (row 14a: Pick's second line); a body a range
// parameter drives stays legacy (row 14b): Sum plans for a scalar x only.
func TestPlanGoldenFunctionOutputs(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc := compileScript(t, ctx, "planOutputs", `res = AddOne(a)
    t = a + 1
    res = t * 2

out, kept = Echo(s)
    out = s ⊕ "!"
    kept = s

out = Pick(s, n)
    out = "none"
    out = n > 0 s ⊕ "?"

res = Outer(a)
    res = Inner(a) + 1

res = Inner(a)
    res = a * 3

res = Sum(a, x)
    res = a + x
`, `n = AddOne(4)
h = "a" ⊕ "b"
o, k = Echo(h)
p = Pick(h, 1)
q = Outer(2)
one = Sum(1, 2)
acc = 0
acc = Sum(acc, 1:4)
n, o, k, p, q, one, acc`)

	plans := slices.Concat(sc.Compiler.Plans...)
	require.Equal(t, []planOwner{
		{Label: "assign n"}, {Label: "assign h"}, {Label: "assign o, k"}, {Label: "assign p"},
		{Label: "assign q"}, {Label: "assign one"}, {Label: "assign acc"}, {Label: "print"},
		{Func: "I64 = AddOne(I64)", Label: "assign t"},
		{Func: "I64 = AddOne(I64)", Label: "assign res"},
		{Func: "Str, Str = Echo(Str)", Label: "assign out"},
		{Func: "Str, Str = Echo(Str)", Label: "assign kept"},
		{Func: "Str = Pick(Str, I64)", Label: "assign out"},
		{Func: "Str = Pick(Str, I64)", Label: "assign out"},
		{Func: "I64 = Outer(I64)", Label: "assign res"},
		{Func: "I64 = Inner(I64)", Label: "assign res"},
		{Func: "I64 = Sum(I64, I64)", Label: "assign res"},
	}, planOwners(plans))

	// A function local is a local target; a function body's plan sits one
	// level in.
	require.Equal(t, `    assign t
        source
            t = a + 1

        execute
            %t0 = eval I64 a + 1

        commit
            t = %t0
`, plans[8].Render(false))
	// Row 14: a direct scalar output is a plain store.
	require.Equal(t, `    assign res
        source
            res = t * 2

        execute
            %t0 = eval I64 t * 2

        commit
            output res = %t0
`, plans[9].Render(true))
	// Row 14i: a heap output takes an owned outcome and releases what it held.
	require.Equal(t, `    assign out
        source
            out = s ⊕ "!"

        execute
            %t0 = eval owned Str s ⊕ "!"

        commit
            output out = %t0 [move]

        release
            drop out [replaced]
`, plans[10].Render(true))
	// A borrowed input survives the call, so the output gets its own copy.
	require.Equal(t, `    assign kept
        source
            kept = s

        execute
            %t0 = eval borrowed Str s

        commit
            output kept = %t0 [copy]

        release
            drop kept [replaced]
`, plans[11].Render(true))
	// A static string entering an output whose type owns heap is copied.
	require.Equal(t, `    assign out
        source
            out = "none"

        execute
            %t0 = eval Str "none"

        commit
            output out = %t0 [copy]

        release
            drop out [replaced]
`, plans[12].Render(true))
	// Row 14a: a rejected gate leaves an output holding what it held.
	require.Equal(t, `    assign out
        source
            out = n > 0 s ⊕ "?"

        execute
            %t0 = check I64 n > 0
            gate %t0
                %t1 = eval owned Str s ⊕ "?"

        commit
            output out = %t1 [move] [on-skip=keep]

        release
            drop out [replaced]
`, plans[13].Render(true))
}

// Plan §4, §9 and matrix rows 5e, 15, 16: a statement's condition plans as a
// check, and a gate takes its outcome and admits the values beneath it. A
// rejected gate leaves every mapping unapplied, so each binding carries a
// skip policy, and the two mappings of a swap still land together. What the
// check built is released; a borrow it read is not.
func TestPlanGoldenGates(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc := compileScript(t, ctx, "planGates", `s = MkStr(x)
    s = "s-x"
`, `n = 3
x = 1
x = n > 0 5
t = "heap" ⊕ "!"
u = "old" ⊕ "!"
fresh = n > 9 t
t, u = n > 0 u, t
arr = [10 20 30]
x = arr[1] > -1 arr[9] || 8
hc = MkStr(n) > "a" 7
bc = t > "abc" 1
_ = n > 0 MkStr(n)
x, fresh, t, u, hc, bc`)

	plans := slices.Concat(sc.Compiler.Plans...)
	require.Equal(t, []planOwner{
		{Label: "assign n"}, {Label: "assign x"}, {Label: "assign x"}, {Label: "assign t"},
		{Label: "assign u"}, {Label: "assign fresh"}, {Label: "assign t, u"}, {Label: "assign arr"},
		{Label: "assign x"}, {Label: "assign hc"}, {Label: "assign bc"}, {Label: "assign _"},
		{Label: "print"},
		{Func: "Str = MkStr(I64)", Label: "assign s"},
	}, planOwners(plans))

	// An existing target keeps its value where the gate rejects.
	require.Equal(t, `assign x
    source
        x = n > 0 5

    execute
        %t0 = check I64 n > 0
        gate %t0
            %t1 = eval I64 5

    commit
        x = %t1 [on-skip=keep]
`, plans[2].Render(true))
	// A fresh target holds zero there, and has no old value to release.
	require.Equal(t, `assign fresh
    source
        fresh = n > 9 t

    execute
        %t0 = check I64 n > 9
        gate %t0
            %t1 = eval borrowed Str t

    commit
        fresh = %t1 [copy] [on-skip=zero]
`, plans[5].Render(true))
	// A gate rejects both mappings or neither, so each borrow still takes its
	// owner's old value.
	require.Equal(t, `assign t, u
    source
        t, u = n > 0 u, t

    execute
        %t0 = check I64 n > 0
        gate %t0
            %t1 = eval borrowed Str u
            %t2 = eval borrowed Str t

    commit
        t = %t1 [move] [on-skip=keep]
        u = %t2 [move] [on-skip=keep]
`, plans[6].Render(true))
	// A read in the condition splits out before the check, and a first sits in
	// the gate's region like any value.
	require.Equal(t, `assign x
    source
        x = arr[1] > -1 arr[9] || 8

    execute
        %t0 = eval I64 arr[1] [on-oob=skip]
        %t1 = check I64 %t0 > (-1)
        gate %t1
            %t2 =
                first I64
                    %t3 = eval I64 arr[9] [on-oob=fallback]
                fallback
                    %t4 = eval I64 8

    commit
        x = %t2 [on-skip=keep]
`, plans[8].Render(false))
	// The gate only tests the check, so the string the check built is released
	// right after comparing, before the gate's region runs.
	require.Equal(t, `assign hc
    source
        hc = MkStr(n) > "a" 7

    execute
        %t0 = check owned Str MkStr(n) > "a"
        drop %t0
        gate %t0
            %t1 = eval I64 7

    commit
        hc = %t1 [on-skip=zero]
`, plans[9].Render(true))
	// A binding the check read stays its owner's.
	require.Equal(t, `assign bc
    source
        bc = t > "abc" 1

    execute
        %t0 = check borrowed Str t > "abc"
        gate %t0
            %t1 = eval I64 1

    commit
        bc = %t1 [on-skip=zero]
`, plans[10].Render(true))
	// Row 5e: a discard keeps nothing, so it carries no policy; what its eval
	// built is released in the release block where the gate admitted it.
	require.Equal(t, `assign _
    source
        _ = n > 0 MkStr(n)

    execute
        %t0 = check I64 n > 0
        gate %t0
            %t1 = eval owned Str MkStr(n)

    commit
        _ = %t1

    release
        drop %t1
`, plans[11].Render(true))
}

// A planned statement moves the bindings it passes by reference to memory
// before any of its evals run, as a legacy statement does
// (promoteStatementBindings). arr is stored ahead of the call to Bump, not
// where First reads it.
func TestPlanPromotesReferenceArgsFirst(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planPromotion", `r = Bump(x)
    r = x + 1

n = First(v)
    n = 0
    n = v[0]
`, `arr = [5 6]
a, b = Bump(1), First(arr)
a, b`)

	promoted := strings.Index(ir, "store ptr %arr_new, ptr %arr.mem")
	firstEval := strings.Index(ir, "%Bump_ret = call")
	require.NotEqual(t, -1, promoted, "expected arr to be stored to memory")
	require.NotEqual(t, -1, firstEval, "expected the call to Bump")
	require.Less(t, promoted, firstEval, "arr must reach memory before the statement's first eval")
}

// Plan §4, §12 and matrix rows 15, 19: an && plans as one last however long
// its chain, in a gate and in value position. A gate takes the last's own
// outcome. A value last yields its final side's value where every check
// before it held, so its binding carries a skip policy and takes nothing from
// another binding. What a check built is released; a discarded final side is
// released where it ran.
func TestPlanGoldenLasts(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc := compileScript(t, ctx, "planLasts", `s = MkStr(x)
    s = "s-x"
`, `n = 3
x = 1
three = n > 0 && MkStr(n) > "a" && MkStr(x) > "a" 7
t = "heap" ⊕ "!"
u = "old" ⊕ "!"
t = MkStr(n) > "a" && MkStr(x)
t, u = n > 0 && u, t
arr = [10 20 30]
x = n > 0 && n > 1 && arr[9]
x = n > 0 n > 2 && 10
_ = n > 0 && MkStr(n)
lb = n > 0 && MkStr(n) > "a"
x, three, t, u, lb`)

	plans := slices.Concat(sc.Compiler.Plans...)
	require.Equal(t, []planOwner{
		{Label: "assign n"}, {Label: "assign x"}, {Label: "assign three"}, {Label: "assign t"},
		{Label: "assign u"}, {Label: "assign t"}, {Label: "assign t, u"}, {Label: "assign arr"},
		{Label: "assign x"}, {Label: "assign x"}, {Label: "assign _"}, {Label: "assign lb"},
		{Label: "print"},
		{Func: "Str = MkStr(I64)", Label: "assign s"},
	}, planOwners(plans))

	// A gate's conjuncts are the sides of one last of the final one's type,
	// and the gate takes it. Each check is only tested, so the string each
	// built is released inline.
	require.Equal(t, `assign three
    source
        three = n > 0 && MkStr(n) > "a" && MkStr(x) > "a" 7

    execute
        %t0 =
            last
                %t1 = check I64 n > 0
            next
                %t2 = check owned Str MkStr(n) > "a"
                drop %t2
            next
                %t3 = check owned Str MkStr(x) > "a"
                drop %t3
        gate %t0
            %t4 = eval I64 7

    commit
        three = %t4 [on-skip=zero]
`, plans[2].Render(true))
	// A value last moves what its final side built, and what its check built
	// is only tested.
	require.Equal(t, `assign t
    source
        t = MkStr(n) > "a" && MkStr(x)

    execute
        %t0 =
            last Str
                %t1 = check owned Str MkStr(n) > "a"
                drop %t1
            next
                %t2 = eval owned Str MkStr(x)

    commit
        t = %t0 [move] [on-skip=keep]

    release
        drop t [replaced]
`, plans[5].Render(true))
	// A last may skip its own mapping, so neither borrow takes the other's
	// old value: where a gate moves both strings of a swap, this copies both.
	require.Equal(t, `assign t, u
    source
        t, u = n > 0 && u, t

    execute
        %t0 =
            last Str
                %t1 = check I64 n > 0
            next
                %t2 = eval borrowed Str u
        %t3 = eval borrowed Str t

    commit
        t = %t0 [copy] [on-skip=keep]
        u = %t3 [copy]

    release
        drop t [replaced]
        drop u [replaced]
`, plans[6].Render(true))
	// A chain in value position is one last, and a read in its final side
	// skips it where the read fails.
	require.Equal(t, `assign x
    source
        x = n > 0 && n > 1 && arr[9]

    execute
        %t0 =
            last I64
                %t1 = check I64 n > 0
            next
                %t2 = check I64 n > 1
            next
                %t3 = eval I64 arr[9] [on-oob=skip]

    commit
        x = %t0 [on-skip=keep]
`, plans[8].Render(true))
	// A last in a gate's region is numbered after the gate's check.
	require.Equal(t, `assign x
    source
        x = n > 0 n > 2 && 10

    execute
        %t0 = check I64 n > 0
        gate %t0
            %t1 =
                last I64
                    %t2 = check I64 n > 2
                next
                    %t3 = eval I64 10

    commit
        x = %t1 [on-skip=keep]
`, plans[9].Render(true))
	// A discard keeps nothing: what the final side built is released.
	require.Equal(t, `assign _
    source
        _ = n > 0 && MkStr(n)

    execute
        %t0 =
            last Str
                %t1 = check I64 n > 0
            next
                %t2 = eval owned Str MkStr(n)

    commit
        _ = %t0

    release
        drop %t2
`, plans[10].Render(true))
	// A last that ends in a comparison yields that check's left operand, and
	// what the check built is released inline where it failed.
	require.Equal(t, `assign lb
    source
        lb = n > 0 && MkStr(n) > "a"

    execute
        %t0 =
            last Str
                %t1 = check I64 n > 0
            next
                %t2 = check owned Str MkStr(n) > "a"
                drop %t2 [on-skip]

    commit
        lb = %t0 [move] [on-skip=zero]
`, plans[11].Render(true))
}

// Plan §12 and matrix rows 19, 21: a comparison as a value is one check, whose
// left operand the binding takes where the comparison holds, alone or in a
// gate's region. What an owned left operand built moves where the check holds
// and is released where it skipped.
func TestPlanGoldenCheckValues(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc := compileScript(t, ctx, "planCheckValues", `s = MkStr(x)
    s = "s-x"
`, `a = 3
n = 1
x = 0
x = a > 2
g = n > 0 a > 2
s = "heap" ⊕ "!"
s = MkStr(a) > "zzz"
x, g, s`)

	plans := slices.Concat(sc.Compiler.Plans...)
	require.Equal(t, []planOwner{
		{Label: "assign a"}, {Label: "assign n"}, {Label: "assign x"}, {Label: "assign x"},
		{Label: "assign g"}, {Label: "assign s"}, {Label: "assign s"},
		{Label: "print"},
		{Func: "Str = MkStr(I64)", Label: "assign s"},
	}, planOwners(plans))

	require.Equal(t, `assign x
    source
        x = a > 2

    execute
        %t0 = check I64 a > 2

    commit
        x = %t0 [on-skip=keep]
`, plans[3].Render(false))
	require.Equal(t, `assign g
    source
        g = n > 0 a > 2

    execute
        %t0 = check I64 n > 0
        gate %t0
            %t1 = check I64 a > 2

    commit
        g = %t1 [on-skip=zero]
`, plans[4].Render(false))
	require.Equal(t, `assign s
    source
        s = MkStr(a) > "zzz"

    execute
        %t0 = check owned Str MkStr(a) > "zzz"
        drop %t0 [on-skip]

    commit
        s = %t0 [move] [on-skip=keep]

    release
        drop s [replaced]
`, plans[6].Render(true))
}

// Plan §3 and matrix rows 29, 29b, 29c: a print whose arguments are ordinary
// plans as one invocation. A string literal is the invocation's own operand,
// an owned slot is taken by it, and a print that can fail stays legacy.
func TestPlanGoldenPrints(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc := compileScript(t, ctx, "planPrints", `out, kept = Echo(s)
    out = s ⊕ "!"
    kept = s

res = Shout(a)
    "in:", a
    res = a + 1
`, `n = 4
h = "a" ⊕ "b"
"hello"
"n: -n", n
h, h ⊕ "!"
Echo(h)
[1 2] ⊕ [3]
m = Shout(n)
n > 3
n > 3 && n
m`)

	plans := slices.Concat(sc.Compiler.Plans...)
	require.Equal(t, []planOwner{
		{Label: "assign n"}, {Label: "assign h"},
		{Label: "print"}, {Label: "print"}, {Label: "print"}, {Label: "print"}, {Label: "print"},
		{Label: "assign m"}, {Label: "print"},
		{Func: "Str, Str = Echo(Str)", Label: "assign out"},
		{Func: "Str, Str = Echo(Str)", Label: "assign kept"},
		{Func: "I64 = Shout(I64)", Label: "print"},
		{Func: "I64 = Shout(I64)", Label: "assign res"},
	}, planOwners(plans))

	// A print of literals alone has no eval.
	require.Equal(t, `print
    source
        "hello"

    execute
        print "hello"
`, plans[2].Render(true))
	// A literal with a marker stays the invocation's operand: it reads n in
	// place and is never built as one string, where the same literal as a
	// value is an owned string.
	require.Equal(t, `print
    source
        "n: -n", n

    execute
        %t0 = eval I64 n
        print "n: -n", %t0
`, plans[3].Render(true))
	// The invocation reads a binding's heap value and takes a temporary's.
	require.Equal(t, `print
    source
        h, h ⊕ "!"

    execute
        %t0 = eval borrowed Str h
        %t1 = eval owned Str h ⊕ "!"
        print %t0, %t1 [move]
`, plans[4].Render(true))
	// Row 29c: every slot of a multi-output call prints, each owned one taken.
	require.Equal(t, `print
    source
        Echo(h)

    execute
        %t0 = eval owned Str, owned Str Echo(h)
        print %t0#0 [move], %t0#1 [move]
`, plans[5].Render(true))
	require.Equal(t, `print
    source
        [1 2] ⊕ [3]

    execute
        %t0 = eval owned [I64] [1 2] ⊕ [3]
        print %t0 [move]
`, plans[6].Render(true))
	// A print in a function body sits in that function's block.
	require.Equal(t, `    print
        source
            "in:", a

        execute
            %t0 = eval I64 a
            print "in:", %t0
`, plans[11].Render(false))
}

// Plan §9 and matrix rows 5d, 7: an index read outside a literal cell and a
// call argument gives its eval the out-of-bounds scope of its outcome, and
// each mapping of that outcome says what its target holds where the outcome
// skipped. A print with a read stays legacy (row 31).
func TestPlanGoldenCheckedReads(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc := compileScript(t, ctx, "planCheckedReads", `res = First(v)
    res = 0
    res = v[0]

res = Loud(x)
    res = x
`, `arr = [10 20 30]
sarr = ["x" "y"]
keep = 7
keep = keep * arr[5]
fresh = Loud(1) + arr[9]
s = "old" ⊕ "!"
s = s ⊕ sarr[9]
_ = sarr[1]
h1 = "one" ⊕ "!"
h2 = "two" ⊕ "!"
h1, h2, keep = h2, h1, arr[arr[9]]
h1
h1, h2 = h2, sarr[9]
r = First(arr)
arr[1]
keep, fresh, s, h1, h2, r`)

	plans := slices.Concat(sc.Compiler.Plans...)
	require.Equal(t, []planOwner{
		{Label: "assign arr"}, {Label: "assign sarr"}, {Label: "assign keep"}, {Label: "assign keep"},
		{Label: "assign fresh"}, {Label: "assign s"}, {Label: "assign s"}, {Label: "assign _"},
		{Label: "assign h1"}, {Label: "assign h2"}, {Label: "assign h1, h2, keep"}, {Label: "print"},
		{Label: "assign h1, h2"}, {Label: "assign r"}, {Label: "print"},
		{Func: "I64 = Loud(I64)", Label: "assign res"},
		{Func: "I64 = First([I64])", Label: "assign res"},
		{Func: "I64 = First([I64])", Label: "assign res"},
	}, planOwners(plans))

	// An existing target keeps its value; the checked read splits out before
	// the multiplication so OOB skips the work.
	require.Equal(t, `assign keep
    source
        keep = keep * arr[5]

    execute
        %t0 = eval I64 arr[5] [on-oob=skip]
        %t1 = eval I64 keep * %t0

    commit
        keep = %t1 [on-skip=keep]
`, plans[3].Render(false))
	// A target the statement introduces holds zero, and the checked read runs
	// before Loud(1) so OOB suppresses the call (plan §3).
	require.Equal(t, `assign fresh
    source
        fresh = Loud(1) + arr[9]

    execute
        %t0 = eval I64 arr[9] [on-oob=skip]
        %t1 = eval I64 Loud(1) + %t0

    commit
        fresh = %t1 [on-skip=zero]
`, plans[4].Render(false))
	// The checked read splits out before the concatenation, which reads the
	// element where sarr holds it; on OOB nothing is built, and the old value
	// is released only where the mapping replaced it.
	require.Equal(t, `assign s
    source
        s = s ⊕ sarr[9]

    execute
        %t0 = eval borrowed Str sarr[9] [on-oob=skip]
        %t1 = eval owned Str s ⊕ %t0

    commit
        s = %t1 [move] [on-skip=keep]

    release
        drop s [replaced]
`, plans[6].Render(true))
	// Row 5d: a discard keeps nothing, and a borrowed element leaves nothing to
	// release.
	require.Equal(t, `assign _
    source
        _ = sarr[1]

    execute
        %t0 = eval borrowed Str sarr[1] [on-oob=skip]

    commit
        _ = %t0
`, plans[7].Render(true))
	// A swap beside a nested read still moves: both of its mappings always
	// commit, and the inner read splits out before the outer read.
	require.Equal(t, `assign h1, h2, keep
    source
        h1, h2, keep = h2, h1, arr[arr[9]]

    execute
        %t0 = eval borrowed Str h2
        %t1 = eval borrowed Str h1
        %t2 = eval I64 arr[9] [on-oob=skip]
        %t3 = eval I64 arr[%t2] [on-oob=skip]

    commit
        h1 = %t0 [move]
        h2 = %t1 [move]
        keep = %t3 [on-skip=keep]
`, plans[10].Render(true))
	// h2's replacement may skip, so h1 cannot take the value h2 holds.
	require.Equal(t, `assign h1, h2
    source
        h1, h2 = h2, sarr[9]

    execute
        %t0 = eval borrowed Str h2
        %t1 = eval borrowed Str sarr[9] [on-oob=skip]

    commit
        h1 = %t0 [copy]
        h2 = %t1 [copy] [on-skip=keep]

    release
        drop h1 [replaced]
        drop h2 [replaced]
`, plans[12].Render(true))
	// An output is never fresh, so it keeps the value it holds.
	require.Equal(t, `    assign res
        source
            res = v[0]

        execute
            %t0 = eval I64 v[0] [on-oob=skip]

        commit
            output res = %t0 [on-skip=keep]
`, plans[17].Render(false))
}

// Plan §4, §9 and matrix row 7b: a || after an index read plans as a first.
// The read falls back where it fails, so its mapping carries a skip policy
// only when the last side can fail too, and a chain is one first. A print
// with a fallback stays legacy.
func TestPlanGoldenFallbacks(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc := compileScript(t, ctx, "planFallbacks", `res = At(v, i)
    res = v[i] || -1
`, `arr = [10 20 30]
sarr = ["x" "y"]
h = "heap" ⊕ "!"
a = arr[9] || -1
s = "old" ⊕ "!"
s
s = sarr[9] || h
c = arr[9] || arr[8] || -3
g = 5
g = arr[9] || arr[8]
_ = sarr[9] || (h ⊕ "?")
p, q = arr[9] || -1, 5
r = At(arr, 9)
w = (arr[9] + 1) || -1
arr[9] || -1
a, s, c, g, p, q, r, w`)

	plans := slices.Concat(sc.Compiler.Plans...)
	require.Equal(t, []planOwner{
		{Label: "assign arr"}, {Label: "assign sarr"}, {Label: "assign h"}, {Label: "assign a"},
		{Label: "assign s"}, {Label: "print"}, {Label: "assign s"}, {Label: "assign c"},
		{Label: "assign g"}, {Label: "assign g"}, {Label: "assign _"}, {Label: "assign p, q"},
		{Label: "assign r"}, {Label: "assign w"}, {Label: "print"},
		{Func: "I64 = At([I64], I64)", Label: "assign res"},
	}, planOwners(plans))

	// A fresh target and an existing one read alike: the first always yields.
	require.Equal(t, `assign a
    source
        a = arr[9] || -1

    execute
        %t0 =
            first I64
                %t1 = eval I64 arr[9] [on-oob=fallback]
            fallback
                %t2 = eval I64 -1

    commit
        a = %t0
`, plans[3].Render(true))
	// Both sides are borrowed, the element where sarr holds it, so the commit
	// copies whichever yields and nothing is dropped.
	require.Equal(t, `assign s
    source
        s = sarr[9] || h

    execute
        %t0 =
            first Str
                %t1 = eval borrowed Str sarr[9] [on-oob=fallback]
            fallback
                %t2 = eval borrowed Str h

    commit
        s = %t0 [copy]

    release
        drop s [replaced]
`, plans[6].Render(true))
	// A chain is one first, however it is grouped.
	require.Equal(t, `assign c
    source
        c = arr[9] || arr[8] || -3

    execute
        %t0 =
            first I64
                %t1 = eval I64 arr[9] [on-oob=fallback]
            fallback
                %t2 = eval I64 arr[8] [on-oob=fallback]
            fallback
                %t3 = eval I64 -3

    commit
        c = %t0
`, plans[7].Render(false))
	// A last side that can fail skips the outcome, so the target keeps its
	// value.
	require.Equal(t, `assign g
    source
        g = arr[9] || arr[8]

    execute
        %t0 =
            first I64
                %t1 = eval I64 arr[9] [on-oob=fallback]
            fallback
                %t2 = eval I64 arr[8] [on-oob=skip]

    commit
        g = %t0 [on-skip=keep]
`, plans[9].Render(false))
	// A discard releases each owned side where it built.
	require.Equal(t, `assign _
    source
        _ = sarr[9] || (h ⊕ "?")

    execute
        %t0 =
            first Str
                %t1 = eval borrowed Str sarr[9] [on-oob=fallback]
            fallback
                %t2 = eval owned Str h ⊕ "?"

    commit
        _ = %t0

    release
        drop %t2
`, plans[10].Render(true))
	// The eval after a first takes the ID after its sides.
	require.Equal(t, `assign p, q
    source
        p, q = arr[9] || -1, 5

    execute
        %t0 =
            first I64
                %t1 = eval I64 arr[9] [on-oob=fallback]
            fallback
                %t2 = eval I64 -1
        %t3 = eval I64 5

    commit
        p = %t0
        q = %t3
`, plans[11].Render(false))
	// A side's read splits out before its arithmetic, failing to the fallback.
	require.Equal(t, `assign w
    source
        w = (arr[9] + 1) || -1

    execute
        %t0 =
            first I64
                %t1 = eval I64 arr[9] [on-oob=fallback]
                %t2 = eval I64 %t1 + 1
            fallback
                %t3 = eval I64 -1

    commit
        w = %t0
`, plans[13].Render(false))
	require.Equal(t, `    assign res
        source
            res = v[i] || -1

        execute
            %t0 =
                first I64
                    %t1 = eval I64 v[i] [on-oob=fallback]
                fallback
                    %t2 = eval I64 -1

        commit
            output res = %t0
`, plans[15].Render(false))
}

// Plan §4, §12: a side of a first takes its kind from the side itself, as a
// last's sides do — a comparison is a check, a value-position && is a last
// that binds no outcome, and any other side is an eval. A fallback resolves a
// failed access anywhere in the side before it, and a mapping names the node
// each side supplies its value from.
func TestPlanGoldenFirstConditions(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planFirstConditions", `s = MkStr(x)
    s = "s-x"
`, `sarr = ["x" "y"]
arr = [10 20 30]
h = "heap" ⊕ "!"
a = 5
b = 0
x = a > 2 || 7
n = 1
n = a > 9 || a > 1
z = a > 0 && 11 || 13
u = a > 9 && 1 || b > 0 && 2
c = 1 < 2 && arr[9] || -1
d = arr[9] > 0 && 1 || -1
s = sarr[9] > "a" || h
t = MkStr(a) > "a" && MkStr(b) || h
p, q = a > 0 && 11 || 13, 5
g = a > 0 && sarr[9] || b > 0 && sarr[1]
x, n, z, u, c, d, p, q
s, t, h, g`)

	require.Equal(t, []string{"assign sarr", "assign arr", "assign h", "assign a", "assign b", "assign x",
		"assign n", "assign n", "assign z", "assign u", "assign c", "assign d", "assign s", "assign t",
		"assign p, q", "assign g"}, planLabels(plans))

	// A check side yields its left operand; the last side always yields, so
	// the mapping always commits.
	require.Equal(t, `assign x
    source
        x = a > 2 || 7

    execute
        %t0 =
            first I64
                %t1 = check I64 a > 2
            fallback
                %t2 = eval I64 7

    commit
        x = %t0
`, plans[5].Render(false))
	// A check as the last side can fail, so the binding keeps its value.
	require.Equal(t, `assign n
    source
        n = a > 9 || a > 1

    execute
        %t0 =
            first I64
                %t1 = check I64 a > 9
            fallback
                %t2 = check I64 a > 1

    commit
        n = %t0 [on-skip=keep]
`, plans[7].Render(false))
	// An && side is a last that binds no outcome: its head sits where the
	// outcome line would have gone, and its value reaches the mapping through
	// the first's outcome.
	require.Equal(t, `assign z
    source
        z = a > 0 && 11 || 13

    execute
        %t0 =
            first I64
                last I64
                    %t1 = check I64 a > 0
                next
                    %t2 = eval I64 11
            fallback
                %t3 = eval I64 13

    commit
        z = %t0
`, plans[8].Render(false))
	// Every side may be a last, and the IDs stay dense through each one's own
	// sides. Where no side yields, a fresh binding holds its zero.
	require.Equal(t, `assign u
    source
        u = a > 9 && 1 || b > 0 && 2

    execute
        %t0 =
            first I64
                last I64
                    %t1 = check I64 a > 9
                next
                    %t2 = eval I64 1
            fallback
                last I64
                    %t3 = check I64 b > 0
                next
                    %t4 = eval I64 2

    commit
        u = %t0 [on-skip=zero]
`, plans[9].Render(false))
	// The fallback after a side resolves a failed access anywhere in it, a
	// nested last's final eval included.
	require.Equal(t, `assign c
    source
        c = 1 < 2 && arr[9] || -1

    execute
        %t0 =
            first I64
                last I64
                    %t1 = check I64 1 < 2
                next
                    %t2 = eval I64 arr[9] [on-oob=fallback]
            fallback
                %t3 = eval I64 -1

    commit
        c = %t0
`, plans[10].Render(false))
	// A check inside a nested last splits out its read before comparing.
	require.Equal(t, `assign d
    source
        d = arr[9] > 0 && 1 || -1

    execute
        %t0 =
            first I64
                last I64
                    %t1 = eval I64 arr[9] [on-oob=fallback]
                    %t2 = check I64 %t1 > 0
                next
                    %t3 = eval I64 1
            fallback
                %t4 = eval I64 -1

    commit
        d = %t0
`, plans[11].Render(false))
	// A check side splits out its read and takes its ownership, a borrow of
	// sarr, so neither an OOB read nor a failed comparison leaves a drop.
	require.Equal(t, `assign s
    source
        s = sarr[9] > "a" || h

    execute
        %t0 =
            first Str
                %t1 = eval borrowed Str sarr[9] [on-oob=fallback]
                %t2 = check borrowed Str %t1 > "a"
            fallback
                %t3 = eval borrowed Str h

    commit
        s = %t0 [copy]
`, plans[12].Render(true))
	// A mapping takes a last side's value from its final side, so the
	// transfers name %t2 and %t3; the check before it is only tested, and
	// what it built is released inline once compared.
	require.Equal(t, `assign t
    source
        t = MkStr(a) > "a" && MkStr(b) || h

    execute
        %t0 =
            first Str
                last Str
                    %t1 = check owned Str MkStr(a) > "a"
                    drop %t1
                next
                    %t2 = eval owned Str MkStr(b)
            fallback
                %t3 = eval borrowed Str h

    commit
        t = %t0 [move %t2] [copy %t3]
`, plans[13].Render(true))
	// The value after a first takes the ID after every node inside it, a
	// nested last's own sides included.
	require.Equal(t, `assign p, q
    source
        p, q = a > 0 && 11 || 13, 5

    execute
        %t0 =
            first I64
                last I64
                    %t1 = check I64 a > 0
                next
                    %t2 = eval I64 11
            fallback
                %t3 = eval I64 13
        %t4 = eval I64 5

    commit
        p = %t0
        q = %t4
`, plans[14].Render(false))
	// A fallback resolves a failed read anywhere in the side before it, its
	// nested last's own sides included, and an OOB read builds nothing.
	require.Equal(t, `assign g
    source
        g = a > 0 && sarr[9] || b > 0 && sarr[1]

    execute
        %t0 =
            first Str
                last Str
                    %t1 = check I64 a > 0
                next
                    %t2 = eval borrowed Str sarr[9] [on-oob=fallback]
            fallback
                last Str
                    %t3 = check I64 b > 0
                next
                    %t4 = eval borrowed Str sarr[1] [on-oob=skip]

    commit
        g = %t0 [copy] [on-skip=zero]
`, plans[15].Render(true))
}

// Plan §4, §12 and matrix rows 15, 19: an || plans as a statement's gate and as
// a side of an &&. A first or a last binds an outcome only where something
// names it, so one nested in the other binds none. A node whose value nothing
// takes is only tested, whatever its kind, and what it built is released
// once it ran. A failed access goes to the nearest fallback that follows a
// side holding it, however deep the side, and with none it skips.
func TestPlanGoldenNestedSelections(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planNestedSelections", `s = MkStr(x)
    s = "s-x"
`, `sarr = ["x" "y"]
h = "heap" ⊕ "!"
a = 5
b = 3
n = 1
x = 1
x = a > 9 || b > 0 7
x = a > 9 && b > 0 || n > 0 7
x = (a > 9 || b > 0) && 7
v = (a > 9 || b > 0) && n > 0 14
x = sarr[9] > "a" || MkStr(b) > "a" 7
t = "old" ⊕ "!"
t = n > 0 && (sarr[9] > "a" || sarr[1] > "zz")
u = n > 0 && (sarr[9] > "a" || sarr[8] > "b") || h
y = (sarr[9] || MkStr(b) > "a") && 7
x, v, t, u, y`)

	require.Equal(t, []string{"assign sarr", "assign h", "assign a", "assign b", "assign n", "assign x",
		"assign x", "assign x", "assign x", "assign v", "assign x", "assign t", "assign t", "assign u",
		"assign y"}, planLabels(plans))

	// A gate takes a first's own outcome, as it takes a last's, and the
	// region's values are numbered after the first's sides.
	require.Equal(t, `assign x
    source
        x = a > 9 || b > 0 7

    execute
        %t0 =
            first
                %t1 = check I64 a > 9
            fallback
                %t2 = check I64 b > 0
        gate %t0
            %t3 = eval I64 7

    commit
        x = %t3 [on-skip=keep]
`, plans[6].Render(true))
	// An && side of a gate's first is a last that binds no outcome.
	require.Equal(t, `assign x
    source
        x = a > 9 && b > 0 || n > 0 7

    execute
        %t0 =
            first
                last
                    %t1 = check I64 a > 9
                next
                    %t2 = check I64 b > 0
            fallback
                %t3 = check I64 n > 0
        gate %t0
            %t4 = eval I64 7

    commit
        x = %t4 [on-skip=keep]
`, plans[7].Render(true))
	// An || side of a last is a first that binds no outcome: its head sits
	// where the outcome line would have gone. Before the final side it is
	// only tested, and the final side supplies the value.
	require.Equal(t, `assign x
    source
        x = (a > 9 || b > 0) && 7

    execute
        %t0 =
            last I64
                first
                    %t1 = check I64 a > 9
                fallback
                    %t2 = check I64 b > 0
            next
                %t3 = eval I64 7

    commit
        x = %t0 [on-skip=keep]
`, plans[8].Render(true))
	// A gate's conjuncts are the sides of one last, an || among them.
	require.Equal(t, `assign v
    source
        v = (a > 9 || b > 0) && n > 0 14

    execute
        %t0 =
            last
                first
                    %t1 = check I64 a > 9
                fallback
                    %t2 = check I64 b > 0
            next
                %t3 = check I64 n > 0
        gate %t0
            %t4 = eval I64 14

    commit
        v = %t4 [on-skip=zero]
`, plans[9].Render(true))
	// A gate only tests its first, so what each check built is released inline
	// once it is compared, whichever side yielded.
	require.Equal(t, `assign x
    source
        x = sarr[9] > "a" || MkStr(b) > "a" 7

    execute
        %t0 =
            first
                %t1 = eval borrowed Str sarr[9] [on-oob=fallback]
                %t2 = check borrowed Str %t1 > "a"
            fallback
                %t3 = check owned Str MkStr(b) > "a"
                drop %t3
        gate %t0
            %t4 = eval I64 7

    commit
        x = %t4 [on-skip=keep]
`, plans[10].Render(true))
	// A first that is a last's final side supplies its value from either
	// side; each borrows its element, so a side that failed built nothing.
	require.Equal(t, `assign t
    source
        t = n > 0 && (sarr[9] > "a" || sarr[1] > "zz")

    execute
        %t0 =
            last Str
                %t1 = check I64 n > 0
            next
                first Str
                    %t2 = eval borrowed Str sarr[9] [on-oob=fallback]
                    %t3 = check borrowed Str %t2 > "a"
                fallback
                    %t4 = eval borrowed Str sarr[1] [on-oob=skip]
                    %t5 = check borrowed Str %t4 > "zz"

    commit
        t = %t0 [copy] [on-skip=keep]

    release
        drop t [replaced]
`, plans[12].Render(true))
	// A first in a last in a first: no fallback follows %t5 inside its own
	// first, and the outer one resolves its failure. Every node that can
	// supply the value is copied, so the mapping names none.
	require.Equal(t, `assign u
    source
        u = n > 0 && (sarr[9] > "a" || sarr[8] > "b") || h

    execute
        %t0 =
            first Str
                last Str
                    %t1 = check I64 n > 0
                next
                    first Str
                        %t2 = eval borrowed Str sarr[9] [on-oob=fallback]
                        %t3 = check borrowed Str %t2 > "a"
                    fallback
                        %t4 = eval borrowed Str sarr[8] [on-oob=fallback]
                        %t5 = check borrowed Str %t4 > "b"
            fallback
                %t6 = eval borrowed Str h

    commit
        u = %t0 [copy]
`, plans[13].Render(true))
	// An eval is only tested where nothing takes its value, as a check is.
	require.Equal(t, `assign y
    source
        y = (sarr[9] || MkStr(b) > "a") && 7

    execute
        %t0 =
            last I64
                first
                    %t1 = eval borrowed Str sarr[9] [on-oob=fallback]
                fallback
                    %t2 = check owned Str MkStr(b) > "a"
                    drop %t2
            next
                %t3 = eval I64 7

    commit
        y = %t0 [on-skip=zero]
`, plans[14].Render(true))
}

// A read is a condition wherever one is only tested: an eval that yields
// where its index is in bounds, as a gate's condition, as a side before the
// final one of a last, in a gate and in a value, and as a side of a first only
// tested, whose types it need not share. A string element read borrows from
// its array, so it builds nothing to release, whether or not it yielded.
func TestPlanGoldenReadConditions(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planReadConditions", "", `n = 3
sarr = ["x" "y"]
s = "old" ⊕ "!"
s = sarr[9] "new"
c = sarr[n] && n > 0 7
v = sarr[n] && 7
w = (sarr[n] || n > 0) && 7
s, c, v, w`)

	require.Equal(t, []string{"assign n", "assign sarr", "assign s", "assign s", "assign c", "assign v", "assign w"}, planLabels(plans))
	require.Equal(t, `assign s
    source
        s = sarr[9] "new"

    execute
        %t0 = eval borrowed Str sarr[9] [on-oob=skip]
        gate %t0
            %t1 = eval Str "new"

    commit
        s = %t1 [copy] [on-skip=keep]

    release
        drop s [replaced]
`, plans[3].Render(true))
	require.Equal(t, `assign c
    source
        c = sarr[n] && n > 0 7

    execute
        %t0 =
            last
                %t1 = eval borrowed Str sarr[n] [on-oob=skip]
            next
                %t2 = check I64 n > 0
        gate %t0
            %t3 = eval I64 7

    commit
        c = %t3 [on-skip=zero]
`, plans[4].Render(true))
	require.Equal(t, `assign v
    source
        v = sarr[n] && 7

    execute
        %t0 =
            last I64
                %t1 = eval borrowed Str sarr[n] [on-oob=skip]
            next
                %t2 = eval I64 7

    commit
        v = %t0 [on-skip=zero]
`, plans[5].Render(true))
	require.Equal(t, `assign w
    source
        w = (sarr[n] || n > 0) && 7

    execute
        %t0 =
            last I64
                first
                    %t1 = eval borrowed Str sarr[n] [on-oob=fallback]
                fallback
                    %t2 = check I64 n > 0
            next
                %t3 = eval I64 7

    commit
        w = %t0 [on-skip=zero]
`, plans[6].Render(true))
}

// Plan §4, §12: conditions of several slots plan as checks, firsts and lasts
// of several slots. A side of one slot that pairs with several ends with an
// align, which names a first that binds its outcome for it; a side of several
// before a next in the last a gate takes ends with an all, while an && inside
// a gate's || pairs; and a fallback's call releases the slots it built that no
// slot needed. Each is the design's worked plan of its shape.
func TestPlanGoldenSlots(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planSlots", `a, b = Pair(x, y)
    a = x
    b = y

a, b, c = Triple(x, y, z)
    a = x
    b = y
    c = z

p, q = PairStr(x, y)
    p = MkStr(x) ⊕ "!"
    q = MkStr(y) ⊕ "!"

s = MkStr(x)
    s = "s-x"

y = Loud(x)
    "called -x"
    y = x
`, `fx, fy = Pair(1, 2) > Pair(0, 5) || Loud(7)
g = 4
g = Pair(1, 2) > Pair(0, 1) 7
h = 4
h = Pair(1, 2) > Pair(0, 1) && Triple(1, 2, 3) > Triple(0, 5, 2) 7
m = 0
m = Pair(5, 7) > Pair(1, 8) || Pair(5, 7) > Pair(8, 1)  3
n = 5
lx, ly = n > 2 && Pair(10, 20)
kx, ky = Pair(5, 7) > Pair(9, 2) && 9
c = PairStr(3, 1) > PairStr(2, 0) "match"
j = 4
j = (Pair(1, 2) > Pair(0, 5) && Pair(1, 2) > Pair(0, 5)) || Pair(1, 2) > Pair(5, 0)  7
hoA, hoB = PairStr(3, 1) > PairStr(1, 5) || PairStr(9, 9)
sx, sy = Pair(1, 2) > Pair(5, 0) && (1 > 2 || Loud(7))
q = 4
q = (Pair(5, 7) > Pair(1, 8) && n > 2) || n > 6  3
fx, fy, g, h, m, lx, ly, kx, ky, c, j, hoA, hoB, sx, sy, q`)

	require.Equal(t, []string{"assign fx, fy", "assign g", "assign g", "assign h", "assign h", "assign m",
		"assign m", "assign n", "assign lx, ly", "assign kx, ky", "assign c", "assign j", "assign j",
		"assign hoA, hoB", "assign sx, sy", "assign q", "assign q"}, planLabels(plans))

	require.Equal(t, `assign fx, fy
    source
        fx, fy = Pair(1, 2) > Pair(0, 5) || Loud(7)

    execute
        %t0 =
            first I64, I64
                %t1 = check I64, I64 Pair(1, 2) > Pair(0, 5)
            fallback
                %t2 = eval I64 Loud(7)
                %t3 = align I64, I64 %t2

    commit
        fx = %t0#0
        fy = %t0#1
`, plans[0].Render(false))
	require.Equal(t, `assign g
    source
        g = Pair(1, 2) > Pair(0, 1) 7

    execute
        %t0 = check I64, I64 Pair(1, 2) > Pair(0, 1)
        gate %t0
            %t1 = eval I64 7

    commit
        g = %t1 [on-skip=keep]
`, plans[2].Render(false))
	require.Equal(t, `assign h
    source
        h = Pair(1, 2) > Pair(0, 1) && Triple(1, 2, 3) > Triple(0, 5, 2) 7

    execute
        %t0 =
            last
                %t1 = check I64, I64 Pair(1, 2) > Pair(0, 1)
                %t2 = all %t1
            next
                %t3 = check I64, I64, I64 Triple(1, 2, 3) > Triple(0, 5, 2)
        gate %t0
            %t4 = eval I64 7

    commit
        h = %t4 [on-skip=keep]
`, plans[4].Render(false))
	require.Equal(t, `assign m
    source
        m = Pair(5, 7) > Pair(1, 8) || Pair(5, 7) > Pair(8, 1)  3

    execute
        %t0 =
            first
                %t1 = check I64, I64 Pair(5, 7) > Pair(1, 8)
            fallback
                %t2 = check I64, I64 Pair(5, 7) > Pair(8, 1)
        gate %t0
            %t3 = eval I64 3

    commit
        m = %t3 [on-skip=keep]
`, plans[6].Render(false))
	// One condition gates both slots, so the pair after it takes no align.
	require.Equal(t, `assign lx, ly
    source
        lx, ly = n > 2 && Pair(10, 20)

    execute
        %t0 =
            last I64, I64
                %t1 = check I64 n > 2
            next
                %t2 = eval I64, I64 Pair(10, 20)

    commit
        lx = %t0#0 [on-skip=zero]
        ly = %t0#1 [on-skip=zero]
`, plans[8].Render(false))
	require.Equal(t, `assign kx, ky
    source
        kx, ky = Pair(5, 7) > Pair(9, 2) && 9

    execute
        %t0 =
            last I64, I64
                %t1 = check I64, I64 Pair(5, 7) > Pair(9, 2)
            next
                %t2 = eval I64 9
                %t3 = align I64, I64 %t2

    commit
        kx = %t0#0 [on-skip=zero]
        ky = %t0#1 [on-skip=zero]
`, plans[9].Render(false))
	require.Equal(t, `assign c
    source
        c = PairStr(3, 1) > PairStr(2, 0) "match"

    execute
        %t0 = check owned Str, owned Str PairStr(3, 1) > PairStr(2, 0)
        drop %t0#0
        drop %t0#1
        gate %t0
            %t1 = eval Str "match"

    commit
        c = %t1 [on-skip=zero]
`, plans[10].Render(true))
	require.Equal(t, `assign j
    source
        j = (Pair(1, 2) > Pair(0, 5) && Pair(1, 2) > Pair(0, 5)) || Pair(1, 2) > Pair(5, 0)  7

    execute
        %t0 =
            first
                last
                    %t1 = check I64, I64 Pair(1, 2) > Pair(0, 5)
                next
                    %t2 = check I64, I64 Pair(1, 2) > Pair(0, 5)
            fallback
                %t3 = check I64, I64 Pair(1, 2) > Pair(5, 0)
        gate %t0
            %t4 = eval I64 7

    commit
        j = %t4 [on-skip=keep]
`, plans[12].Render(false))
	require.Equal(t, `assign hoA, hoB
    source
        hoA, hoB = PairStr(3, 1) > PairStr(1, 5) || PairStr(9, 9)

    execute
        %t0 =
            first Str, Str
                %t1 = check owned Str, owned Str PairStr(3, 1) > PairStr(1, 5)
                drop %t1#0 [on-fallback]
                drop %t1#1 [on-fallback]
            fallback
                %t2 = eval owned Str, owned Str PairStr(9, 9)
                drop %t2#0 [unneeded]
                drop %t2#1 [unneeded]

    commit
        hoA = %t0#0 [move]
        hoB = %t0#1 [move]
`, plans[13].Render(true))
	require.Equal(t, `assign sx, sy
    source
        sx, sy = Pair(1, 2) > Pair(5, 0) && (1 > 2 || Loud(7))

    execute
        %t0 =
            last I64, I64
                %t1 = check I64, I64 Pair(1, 2) > Pair(5, 0)
            next
                %t2 =
                    first I64
                        %t3 = check I64 1 > 2
                    fallback
                        %t4 = eval I64 Loud(7)
                %t5 = align I64, I64 %t2

    commit
        sx = %t0#0 [on-skip=zero]
        sy = %t0#1 [on-skip=zero]
`, plans[14].Render(false))
	// A gate only tests its first, whose slots have no value: a side of one
	// slot, or a last's final side of one, gates every slot with no align.
	require.Equal(t, `assign q
    source
        q = (Pair(5, 7) > Pair(1, 8) && n > 2) || n > 6  3

    execute
        %t0 =
            first
                last
                    %t1 = check I64, I64 Pair(5, 7) > Pair(1, 8)
                next
                    %t2 = check I64 n > 2
            fallback
                %t3 = check I64 n > 6
        gate %t0
            %t4 = eval I64 3

    commit
        q = %t4 [on-skip=keep]
`, plans[16].Render(false))
}

// Plan §4, §12: an || in a comparison's operand, below its operators, is one
// of the check's selections, a first of its own (an && there splits, as
// TestPlanGoldenChecksFirst pins): it binds an outcome just before the check
// in its region, in a value region, a side or a gate's condition, and the
// check spells its subtree as that outcome. A comparison inside a selection
// has the selections of its own operands. What a check's selection only tests
// is released, and nothing it supplies; a read inside it is its own, which its
// fallback resolves, and none of the check's.
func TestPlanGoldenSelections(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planSelections", `a, b = Pair(x, y)
    a = x
    b = y

s = MkStr(x)
    s = "s-x"

y = Loud(x)
    "called -x"
    y = x
`, `u, v = 9, 9
u, v = Pair(1, 2) > Pair(0, 5) && ((Pair(10, 10) ÷ (Pair(1, 2) > Pair(0, 5) || Pair(Loud(7), Loud(8)))) > 0)
n = 5
g = 4
g = (n > 9 || 4) > 3 7
x = 6
x = (MkStr(1) > "a" && 5 || 7) > 0
k = 6
k = (n > 9 || 4) > 3 && 7
w = 6
w = ((n > 9 || 5) > 0 || 7) > 1
arr = [1 2]
r = 6
r = (arr[9] > 0 || 4) > 3
u, v, g, x, k, w, r`)

	require.Equal(t, []string{"assign u, v", "assign u, v", "assign n", "assign g", "assign g", "assign x", "assign x",
		"assign k", "assign k", "assign w", "assign w", "assign arr", "assign r", "assign r"}, planLabels(plans))

	require.Equal(t, `assign u, v
    source
        u, v = Pair(1, 2) > Pair(0, 5) && ((Pair(10, 10) ÷ (Pair(1, 2) > Pair(0, 5) || Pair(Loud(7), Loud(8)))) > 0)

    execute
        %t0 =
            last I64, I64
                %t1 = check I64, I64 Pair(1, 2) > Pair(0, 5)
            next
                %t2 =
                    first I64, I64
                        %t3 = check I64, I64 Pair(1, 2) > Pair(0, 5)
                    fallback
                        %t4 = eval I64, I64 Pair(Loud(7), Loud(8))
                %t5 = check I64, I64 (Pair(10, 10) ÷ %t2) > 0

    commit
        u = %t0#0 [on-skip=keep]
        v = %t0#1 [on-skip=keep]
`, plans[1].Render(false))
	require.Equal(t, `assign g
    source
        g = (n > 9 || 4) > 3 7

    execute
        %t0 =
            first I64
                %t1 = check I64 n > 9
            fallback
                %t2 = eval I64 4
        %t3 = check I64 %t0 > 3
        gate %t3
            %t4 = eval I64 7

    commit
        g = %t4 [on-skip=keep]
`, plans[4].Render(false))
	require.Equal(t, `assign x
    source
        x = (MkStr(1) > "a" && 5 || 7) > 0

    execute
        %t0 =
            first I64
                last I64
                    %t1 = check owned Str MkStr(1) > "a"
                    drop %t1
                next
                    %t2 = eval I64 5
            fallback
                %t3 = eval I64 7
        %t4 = check I64 %t0 > 0

    commit
        x = %t4 [on-skip=keep]
`, plans[6].Render(true))
	require.Equal(t, `assign k
    source
        k = (n > 9 || 4) > 3 && 7

    execute
        %t0 =
            last I64
                %t1 =
                    first I64
                        %t2 = check I64 n > 9
                    fallback
                        %t3 = eval I64 4
                %t4 = check I64 %t1 > 3
            next
                %t5 = eval I64 7

    commit
        k = %t0 [on-skip=keep]
`, plans[8].Render(false))
	require.Equal(t, `assign w
    source
        w = ((n > 9 || 5) > 0 || 7) > 1

    execute
        %t0 =
            first I64
                %t1 =
                    first I64
                        %t2 = check I64 n > 9
                    fallback
                        %t3 = eval I64 5
                %t4 = check I64 %t1 > 0
            fallback
                %t5 = eval I64 7
        %t6 = check I64 %t0 > 1

    commit
        w = %t6 [on-skip=keep]
`, plans[10].Render(false))
	require.Equal(t, `assign r
    source
        r = (arr[9] > 0 || 4) > 3

    execute
        %t0 =
            first I64
                %t1 = eval I64 arr[9] [on-oob=fallback]
                %t2 = check I64 %t1 > 0
            fallback
                %t3 = eval I64 4
        %t4 = check I64 %t0 > 3

    commit
        r = %t4 [on-skip=keep]
`, plans[13].Render(false))
}

// Plan §3, §4, §12: an eval reads the conditions its operators apply to, or
// that its read's index or its range's bounds hold, as a check does, in value
// position, a gate and a side alike. One whose every condition is an || that
// cannot fail always yields, so its target needs no skip policy.
func TestPlanGoldenOperatorConditions(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planOperatorConditions", `y = Loud(x)
    "called -x"
    y = x
`, `d = [1 2]
ws = ["a" "b"]
a, n, x = 7, 0, 5
x = (d[9] + 1) + ((7 ÷ n) > 0)
x = (1 > 0 && Loud(5)) + d[9]
k = (n > 0 || a) + 1
x = a > n > -1
s = "old" ⊕ "!"
s = ws[a > 3]
r = 0:(a > 3)
x = d[n > 0] 9
x = ((a > 0) + 1) && 9
x, k, s, r`)

	bySource := make(map[string]*pir.AssignPlan, len(plans))
	for _, p := range plans {
		bySource[p.Source] = p
	}

	want := []string{`assign x
    source
        x = (d[9] + 1) + ((7 ÷ n) > 0)

    execute
        %t0 = eval I64 d[9] [on-oob=skip]
        %t1 = check I64 (7 ÷ n) > 0
        %t2 = eval I64 (%t0 + 1) + %t1

    commit
        x = %t2 [on-skip=keep]
`, `assign x
    source
        x = (1 > 0 && Loud(5)) + d[9]

    execute
        %t0 = check I64 1 > 0
        %t1 = eval I64 d[9] [on-oob=skip]
        %t2 = eval I64 (%t0 && Loud(5)) + %t1

    commit
        x = %t2 [on-skip=keep]
`, `assign k
    source
        k = (n > 0 || a) + 1

    execute
        %t0 =
            first I64
                %t1 = check I64 n > 0
            fallback
                %t2 = eval I64 a
        %t3 = eval I64 %t0 + 1

    commit
        k = %t3
`, `assign x
    source
        x = a > n > -1

    execute
        %t0 = check I64 a > n
        %t1 = check I64 %t0 > (-1)

    commit
        x = %t1 [on-skip=keep]
`, `assign s
    source
        s = ws[a > 3]

    execute
        %t0 = check I64 a > 3
        %t1 = eval borrowed Str ws[%t0] [on-oob=skip]

    commit
        s = %t1 [copy] [on-skip=keep]

    release
        drop s [replaced]
`, `assign r
    source
        r = 0:(a > 3)

    execute
        %t0 = check I64 a > 3
        %t1 = eval I64:I64:I64 0:%t0

    commit
        r = %t1 [on-skip=zero]
`, `assign x
    source
        x = d[n > 0] 9

    execute
        %t0 = check I64 n > 0
        %t1 = eval I64 d[%t0] [on-oob=skip]
        gate %t1
            %t2 = eval I64 9

    commit
        x = %t2 [on-skip=keep]
`, `assign x
    source
        x = ((a > 0) + 1) && 9

    execute
        %t0 =
            last I64
                %t1 = check I64 a > 0
                %t2 = eval I64 %t1 + 1
            next
                %t3 = eval I64 9

    commit
        x = %t0 [on-skip=keep]
`}
	for _, plan := range want {
		_, source, _ := strings.Cut(plan, "    source\n        ")
		source, _, _ = strings.Cut(source, "\n")
		require.Contains(t, bySource, source)
		require.Equal(t, plan, bySource[source].Render(true))
	}
}

// functionIR returns the IR of a function of params, called with args, that
// keeps 5 where expr does not yield. Nothing in it folds, as its body does not
// know its parameters.
func functionIR(t *testing.T, module, params, args, expr string) string {
	t.Helper()
	ir, _ := compileScriptAndCodeIR(t, module, "r = F("+params+")\n    r = 5\n    r = "+expr+"\n", "d = [1 2]\nd\nF("+args+")")
	return ir[strings.LastIndex(ir, "\ndefine "):]
}

// Plan §16 Step 6, eleventh slice: a number's conditions that do no work run
// with no branch between them, ahead of the reads beside them, and one branch
// goes around the operators. The bit it tests also chooses the value that lands.
func TestPlanChecksShareOneBranchIR(t *testing.T) {
	sum := functionIR(t, "planChecksInSum", "a, b", "1, 3", "(a > 0) + (b > 2)")
	entry := irBlock(sum, "entry")
	require.Equal(t, 2, strings.Count(entry, "icmp sgt i64"))
	require.NotContains(t, entry, "slot_held", "no check waits for the one before it")
	need := irCapture(t, entry, `br i1 (%need\d*), label %sel_if,`)
	require.Contains(t, irBlock(sum, "sel_if"), "add i64")
	require.Contains(t, irBlock(sum, "sel_cont"), "select i1 "+need+",")

	inside := irBlock(functionIR(t, "planCheckInsideCheck", "a, b", "1, 3", "((a > b) + 1) > 2"), "entry")
	require.Equal(t, 2, strings.Count(inside, "icmp sgt i64"), "a check and the operator over it take no branch inside another")
	require.Regexp(t, `select i1 %check_held\d*,`, inside)

	onRead := functionIR(t, "planChecksOnRead", "a, b, d", "1, 3, d", "(d[b] > 1) + (a > 0)")
	require.Equal(t, 1, strings.Count(onRead, ", label %sel_if"), "a check on a read adds no branch around its comparison")

	read := functionIR(t, "planChecksBeforeRead", "a, b, d", "1, 3, d", "d[b] + (a > 0)")
	held := irCapture(t, irBlock(read, "entry"), `(%gt_I64\d*) = icmp sgt i64`)
	require.Contains(t, irBlock(read, "entry"), "br i1 "+held+", label %whole_if,")
	require.Contains(t, irBlock(read, "whole_if"), "%idx_in_bounds = icmp ult")
}

// Plan §16 Step 6, eleventh slice: the value of each && below an operator runs
// on a path of its own, which leaves a zero where it did not run, before the
// operator's branch: LLVM makes a small value a select there, and not where it
// shares that branch. A check that does work has run by then, so it does not
// hold the value back, beside the && or inside it. Nor does what does no work.
// A check of a decimal counts as one of a number.
func TestPlanAndValueOwnPathIR(t *testing.T) {
	ir := functionIR(t, "planAndValue", "a, b", "7.5, 3", "((a > 5) && (b * b)) + 1")
	require.Contains(t, irBlock(ir, "entry"), "label %and_value_if,")
	require.Contains(t, irBlock(ir, "and_value_if"), "mul i64")
	require.Contains(t, irBlock(ir, "logical_seed_0_if"), "store i64 0, ptr %logical_slot_0.mem")
	require.Contains(t, irBlock(ir, "sel_if"), "add i64 %logical_slot_0, 1")

	beside := functionIR(t, "planAndValueBesideWork", "a, b", "7, 3", "((a ÷ b) > 1) + ((a > 5) && (a * b)) + ((b > 2) && (a - b))")
	require.Contains(t, irBlock(beside, "and_value_if"), "mul i64")
	second := irCapture(t, beside, `\n(and_value_if\d+):`)
	require.Contains(t, irBlock(beside, second), "sub i64")

	inside := functionIR(t, "planAndValueInsideWork", "a, b", "7, 3", "((((a ÷ b) > 1) + 1) && (a * b)) + 1")
	require.Contains(t, irBlock(inside, "and_value_if"), "mul i64")

	noWork := functionIR(t, "planAndValueAfterNoWork", "a, b", "7, 3", "b + (a > 9 || b) + ((a > 5) && (a * b))")
	require.Contains(t, irBlock(noWork, "and_value_if"), "mul i64")
}

// Allocations show a compile time that grows with the square of a nest's depth,
// without timing anything. DoesWork walks every level below and allocates at
// each sign, so a level must not ask it about the only check that can fail.
// ExprMayFail has to walk a nested || at every level, so it must not allocate.
func TestPlanNestedCheckAllocs(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	for _, nest := range []struct{ name, open, shut string }{
		{"Checks", "-(", " > 0)"},
		{"ReadsBesideAFallback", "d[-", " + (1 > 2 || 0)]"},
		{"Fallbacks", "(a > 9 || -(", " + 1))"},
	} {
		t.Run(nest.name, func(t *testing.T) {
			var allocs []float64
			for _, depth := range []int{128, 256} {
				nested := strings.Repeat(nest.open, depth) + "a" + strings.Repeat(nest.shut, depth)
				// (a > 0) can fail, so x needs its 7 even where the nest cannot.
				script := "a = 1\nd = [1 2]\nx = 7\nx = (a > 0) + " + nested + "\nx, d"
				allocs = append(allocs, testing.AllocsPerRun(1, func() { compileScript(t, ctx, "planNestedCheck", "", script) }))
			}
			require.Less(t, allocs[1], 2.2*allocs[0], "twice the depth takes about twice the allocations")
		})
	}
}

// Plan §16 Step 6, eleventh slice: a check compares on every path, as does a
// read there that does no work, so what did not run reads there as a zero, not
// as memory nothing stored: an element out of bounds, or a divide whose slot
// failed.
func TestPlanSkippedValuesCompareAsZeroIR(t *testing.T) {
	read := functionIR(t, "planSkippedRead", "a, b, d", "1, 3, d", "((a > 0) + d[b]) > 2")
	require.NotContains(t, read, "whole_if")
	require.Regexp(t, `%value_or_zero = select i1 %whole_yielded, i64 %\w+, i64 0\n`, read)

	divide := irBlock(functionIR(t, "planSkippedDivide", "a, b", "1, 3", "((a > 0) ÷ b) > 0"), "entry")
	require.Regexp(t, `store i64 0, ptr %slot_value\.mem, align 8\n\s+br i1 %gt_I64, label %slot_need_if,`, divide)
}

// A side after one whose slots yield apart runs where some slot it needs held
// (plan §4), and each slot's operators only where that slot is needed: the
// side's calls build both slots in the block the side's bit admits, and each
// slot's division sits behind that slot's own bit, so a zero divisor in a slot
// that failed its check never stops the program. The test follows the
// branches, since unoptimized IR can hold a division in a block that never
// runs.
func TestPlanSlotWorkRunsWhereNeeded(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planSlotWork", `a, b = Pair(x, y)
    a = x
    b = y
`, `m = 5
n = 0
a = 8
p, q = 1, 9
p, q = (Pair(1, 1) > Pair(m, n)) && (Pair(a, a) ÷ Pair(n, 1))
p, q`)

	held := regexp.MustCompile(`(%need_any\w*) = or i1 (%\w+), (%\w+)`).FindStringSubmatch(ir)
	require.NotNil(t, held, "the side must run where either slot of its check held")
	require.NotEqual(t, held[2], held[3], "each slot must have a bit of its own")
	require.Contains(t, ir, "br i1 "+held[1]+", label %last_next_if,")
	side := irBlock(ir, "last_next_if")
	require.Equal(t, 2, strings.Count(side, "call void @"), "the side's calls must build both slots, once")
	require.NotContains(t, side, "div_is_zero", "no slot may divide before its own bit admits it")

	for _, bit := range held[2:] {
		admitted := irBlock(ir, irCapture(t, ir, `br i1 `+regexp.QuoteMeta(bit)+`, label %(slot_need_if\w*),`))
		require.Contains(t, admitted, "div_is_zero", "a slot's division must run only where its own bit admits it")
	}
}

// A fallback's call builds both slots, so a slot no one needed is released
// inline right after the call inside its fallback block (plan §8, §12): each
// release branches on the negation of that slot's need bit.
func TestPlanReleasesUnneededSlotWhereItsNodeRanAlone(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planUnneeded", `p, q = PairStr(x, y)
    p = MkStr(x) ⊕ "!"
    q = MkStr(y) ⊕ "!"

s = MkStr(x)
    s = "s-x"
`, `hoA, hoB = PairStr(3, 1) > PairStr(1, 5) || PairStr(9, 9)
hoA, hoB`)

	fallback := irBlock(ir, "first_fallback_if")
	require.Contains(t, fallback, "PairStr", "the fallback call must run inside first_fallback_if")
	slot0Idle := irCapture(t, fallback, `(%slot_idle\d*) = xor i1 %first_failed\d*, true`)
	slot0Need := irCapture(t, fallback, regexp.QuoteMeta(slot0Idle)+` = xor i1 (%first_failed\d*), true`)
	slot0FreeBlock := irBlock(ir, irCapture(t, fallback, `br i1 `+regexp.QuoteMeta(slot0Idle)+`, label %(unneeded_if\d*),`))
	slot0Cont := irCapture(t, fallback, `br i1 `+regexp.QuoteMeta(slot0Idle)+`, label %unneeded_if\d*, label %(unneeded_cont\d*)`)
	require.Contains(t, slot0FreeBlock, "call void @free(ptr ")

	afterSlot0 := irBlock(ir, slot0Cont)
	slot1Idle := irCapture(t, afterSlot0, `(%slot_idle\d*) = xor i1 %first_failed\d*, true`)
	slot1Need := irCapture(t, afterSlot0, regexp.QuoteMeta(slot1Idle)+` = xor i1 (%first_failed\d*), true`)
	slot1FreeBlock := irBlock(ir, irCapture(t, afterSlot0, `br i1 `+regexp.QuoteMeta(slot1Idle)+`, label %(unneeded_if\d*),`))
	require.Contains(t, slot1FreeBlock, "call void @free(ptr ")
	require.NotEqual(t, slot0Need, slot1Need, "each slot must check its own need bit")
}

// A gate reads whether its check yielded and takes nothing, so what the check
// built is released before the gate's region runs (plan §8).
func TestPlanGateReleasesCheckFirst(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planGateRelease", `s = MkStr(x)
    s = "s-x"
`, `n = 3
hc = MkStr(n) > "a" 7
hc`)

	released := strings.Index(ir, "call void @free(ptr %call_final)")
	region := strings.Index(ir, "gate_if:")
	require.NotEqual(t, -1, released, "expected the check's string to be released")
	require.NotEqual(t, -1, region, "expected the gate's region")
	require.Less(t, released, region, "the check's string must be released before the region runs")
}

func compileLastReleaseIR(t *testing.T, name, stmt string) string {
	t.Helper()
	ir, _ := compileScriptAndCodeIR(t, "planLastRelease"+name, `s = MkStr(x)
    s = "s-x"
`, `n = 3
sarr = ["x" "y"]
s = "kept"
`+stmt+`
n, s, sarr`)
	return ir
}

// A last's final side runs only where the checks before it held (plan §8, §12):
//   - A discarded final side releases in the release block behind %last_ran.
//   - A failed checked read builds nothing on OOB; on the in-bounds path the
//     concatenation reads the borrowed element in place and frees nothing.
//   - A failed check releases inline right after comparing inside last_next_if.
//   - Each side of a final || releases inline right after its own comparison.
func TestPlanLastReleasesFinalSideWhereItRan(t *testing.T) {
	t.Run("Discarded", func(t *testing.T) {
		ir := compileLastReleaseIR(t, "Discarded", `_ = n > 9 && MkStr(n)`)
		cleared := strings.Index(ir, "store i1 false, ptr %last_ran.mem")
		parted := strings.Index(ir, "last_next_if:")
		require.NotEqual(t, -1, cleared, "the flag must start false")
		require.NotEqual(t, -1, parted, "expected last_next_if")
		require.Less(t, cleared, parted, "the flag must be cleared before the sides part")
		require.Contains(t, ir, "store i1 true, ptr %last_ran.mem")
		require.Contains(t, ir, "%last_ran = load i1, ptr %last_ran.mem")
		require.Contains(t, ir, "br i1 %last_ran, label %ran_if, label %ran_cont")
		admitted := irBlock(ir, "ran_if")
		require.Contains(t, admitted, "%discard = load ptr, ptr %last_side.mem")
		require.Contains(t, admitted, "call void @free(ptr %discard)")
	})

	t.Run("FailedRead", func(t *testing.T) {
		ir := compileLastReleaseIR(t, "FailedRead", `s = n > 9 && (sarr[9] ⊕ "!")`)
		// Bounds check sits inside last_next_if; fetch and concat sit strictly
		// inside the in-bounds path, so OOB builds and frees nothing.
		nextBlock := irBlock(ir, "last_next_if")
		require.Contains(t, nextBlock, "load i64, ptr %array_len_ptr")
		require.NotContains(t, nextBlock, "%array_element")
		require.NotContains(t, nextBlock, "str_concat")
		require.Contains(t, irBlock(ir, "arr_get_if"), "load ptr, ptr %array_element_ptr")
		selBlock := irBlock(ir, "sel_if")
		require.Contains(t, selBlock, "str_concat")
		require.NotContains(t, selBlock, "call void @free(", "the concatenation reads the borrowed element in place")
		require.NotContains(t, ir, "ran_if:", "no commit-time ran release for a non-discarded checked read")
	})

	t.Run("FailedCheck", func(t *testing.T) {
		ir := compileLastReleaseIR(t, "FailedCheck", `s = n > 9 && MkStr(n) > "a"`)
		nextBlock := irBlock(ir, "last_next_if")
		failedBit := irCapture(t, nextBlock, `(%check_failed\d*) = xor i1 %\w+, true`)
		freeBlock := irBlock(ir, irCapture(t, nextBlock, `br i1 `+regexp.QuoteMeta(failedBit)+`, label %(skip_free_if\d*),`))
		require.Contains(t, freeBlock, "call void @free(ptr ")
		require.NotContains(t, ir, "ran_if:", "failed check releases inline, not at commit")
	})

	t.Run("FinalFirstSide", func(t *testing.T) {
		ir := compileLastReleaseIR(t, "FinalFirstSide", `s = n > 9 && (MkStr(n) > "zzz" || MkStr(n) > "a")`)
		side0 := irBlock(ir, "last_next_if")
		side0Free := irCapture(t, side0, `br i1 %check_failed\d*, label %(skip_free_if\d*),`)
		require.Contains(t, irBlock(ir, side0Free), "call void @free(ptr ")

		side1 := irBlock(ir, "first_fallback_if")
		side1Free := irCapture(t, side1, `br i1 %check_failed\d*, label %(skip_free_if\d*),`)
		require.Contains(t, irBlock(ir, side1Free), "call void @free(ptr ")
		require.NotEqual(t, side0Free, side1Free)
		require.NotContains(t, ir, "ran_if:", "both checks release inline, not at commit")
	})
}

// A final side that is an || releases its first side's failed comparison inline
// before entering its fallback, and its second side's failed comparison inline
// inside its fallback block (plan §12). Where the && stopped before the ||,
// neither side runs or frees anything.
func TestPlanLastReleasesEachSideOfFinalFirstWhereItRan(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planFinalFirstRelease", `s = MkStr(x)
    s = "s-x"
`, `n = 3
s = "kept"
s = n > 9 && (MkStr(n) > "zzz" || MkStr(n) > "a")
n, s`)

	side0 := irBlock(ir, "last_next_if")
	side0Call := irCapture(t, side0, `(%call_final\d*) = load ptr, ptr`)
	side0FreeLabel := irCapture(t, side0, `br i1 %check_failed\d*, label %(skip_free_if\d*),`)
	require.Contains(t, irBlock(ir, side0FreeLabel), "call void @free(ptr "+side0Call+")")
	// Side 0's skip_free_if block must precede first_fallback_if in control flow:
	// skip_free_cont branches directly to first_fallback_if.
	side0Cont := irCapture(t, side0, `br i1 %check_failed\d*, label %`+regexp.QuoteMeta(side0FreeLabel)+`, label %(skip_free_cont\d*)`)
	require.Contains(t, irBlock(ir, side0Cont), "label %first_fallback_if")

	side1 := irBlock(ir, "first_fallback_if")
	side1Call := irCapture(t, side1, `(%call_final\d*) = load ptr, ptr`)
	side1FreeLabel := irCapture(t, side1, `br i1 %check_failed\d*, label %(skip_free_if\d*),`)
	require.Contains(t, irBlock(ir, side1FreeLabel), "call void @free(ptr "+side1Call+")")
	require.NotContains(t, ir, "ran_if:")
}

// In `s = sarr[9] || MkStr(a) > "a" && MkStr(b) > "zzz"`, an OOB read builds
// nothing; on fallback, the tested check MkStr(a) is freed before MkStr(b)
// runs, and MkStr(b) is freed inline inside last_next_if if its comparison
// fails (plan §12).
func TestPlanFirstReleasesLastSideWhereItRan(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planFirstLastRelease", `s = MkStr(x)
    s = "s-x"
`, `a = 5
b = 3
sarr = ["x" "y"]
s = "kept"
s = sarr[9] || MkStr(a) > "a" && MkStr(b) > "zzz"
a, b, s`)

	// sarr[9] borrows only inside arr_get_if (no OOB placeholder allocation).
	require.Contains(t, irBlock(ir, "arr_get_if"), "load ptr, ptr %array_element_ptr")

	// Inside first_fallback_if, tested MkStr(a) is freed before branching to last_next_if.
	fallback := irBlock(ir, "first_fallback_if")
	testedCall := irCapture(t, fallback, `(%call_final\d*) = load ptr, ptr`)
	freePos := strings.Index(fallback, "call void @free(ptr "+testedCall+")")
	nextBranch := strings.Index(fallback, "label %last_next_if")
	require.NotEqual(t, -1, freePos, "tested MkStr(a) must be freed in first_fallback_if")
	require.NotEqual(t, -1, nextBranch, "expected branch to last_next_if")
	require.Less(t, freePos, nextBranch, "tested MkStr(a) must be freed before last_next_if runs")

	// Inside last_next_if, MkStr(b) is freed inline on comparison failure.
	lastNext := irBlock(ir, "last_next_if")
	finalCall := irCapture(t, lastNext, `(%call_final\d*) = load ptr, ptr`)
	freeLabel := irCapture(t, lastNext, `br i1 %check_failed\d*, label %(skip_free_if\d*),`)
	require.Contains(t, irBlock(ir, freeLabel), "call void @free(ptr "+finalCall+")")
	require.NotContains(t, ir, "ran_if:")
}

// A mapping that stores an unmanaged value lands as one store of the value
// its sources' bits select, the binding's own where none yielded, so no
// source lands on a path of its own. One that cannot skip never reads its
// binding: some source yields each of its slots.
func TestPlanStoresLandBySelect(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planSelectLanding", `a, b = Pair(x, y)
    a = x
    b = y
`, `m = 5
p, q = 1, 9
p, q = Pair(m, 2) > Pair(3, m) || (m > 7 && 4)
r, s = Pair(m, 2) > Pair(3, m) || Pair(5, 6)
w = m > 7 && 4
p, q, r, s, w`)

	held := regexp.MustCompile(`%commit_held\d* = load`).FindAllString(ir, -1)
	require.Len(t, held, 3, "only p, q and w, which may skip, keep their bindings' values")
	require.Contains(t, ir, "commit_select")
	require.NotContains(t, ir, "assign_write", "no mapping may land on a path of its own")
}

// A one-slot operator handed an unconverted two-slot need must fail an
// internal width check, even though it would only read slot 0 (plan §16 Step
// 6), and every width-checked mask combinator must reject mismatched widths.
// Valid transitions go through anyOf and spreadScalarYield: when only slot 1
// requests a repeated scalar, anyOf produces a width-1 entry need and
// spreadScalarYield applies the scalar's yield only to slot 1.
func TestSlotMaskWidthChecks(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc := compileScript(t, ctx, "slotMaskWidth", "", `a = 1
b = a + 1
c = a > 0
b, c`)
	c := sc.Compiler

	letAdd := sc.Program.Statements[1].(*ast.LetStatement)
	oneSlotOp := letAdd.Value[0]
	letCmp := sc.Program.Statements[2].(*ast.LetStatement)
	oneSlotCmp := letCmp.Value[0].(*ast.InfixExpression)

	i1 := c.mapToLLVMType(Int{Width: 1})
	falseBit := llvm.ConstInt(i1, 0, false)
	trueBit := llvm.ConstInt(i1, 1, false)
	twoSlotNeed := slotMask{width: 2, bits: []llvm.Value{falseBit, trueBit}}

	// Position builder in a scratch block so mask helpers can emit instructions.
	fnType := llvm.FunctionType(c.Context.VoidType(), []llvm.Type{i1, i1}, false)
	fn := llvm.AddFunction(c.Module, "slot_mask_width_probe", fnType)
	c.builder.SetInsertPointAtEnd(c.Context.AddBasicBlock(fn, "entry"))

	i64 := Int{Width: 64}
	oneSlotEval := &pir.Eval{Result: 0, Expr: oneSlotOp, Slots: []pir.Slot{{Type: i64}}}
	oneSlotCheck := &pir.Check{Result: 0, Expr: oneSlotCmp, Slots: []pir.Slot{{Type: i64}}}
	threeSlotAlignSide := []pir.Node{
		oneSlotCheck,
		&pir.Align{Result: 1, Types: []pir.Type{i64, i64, i64}, Source: 0},
	}

	require.PanicsWithValue(t, "internal: slot mask width 2 does not match 1", func() {
		c.slotwiseValue(oneSlotOp, twoSlotNeed, nil)
	})
	require.PanicsWithValue(t, "internal: slot mask width 2 does not match 1", func() {
		c.slotwiseValue(oneSlotOp, slotMask{width: 2}, nil)
	})
	require.PanicsWithValue(t, "internal: slot mask width 2 does not match 1", func() {
		c.lowerEval(oneSlotEval, twoSlotNeed, nil)
	})
	require.PanicsWithValue(t, "internal: slot mask width 2 does not match 1", func() {
		c.lowerTested(oneSlotCheck, twoSlotNeed)
	})
	require.PanicsWithValue(t, "internal: slot mask width 2 does not match 3", func() {
		c.lowerTestedSide(threeSlotAlignSide, twoSlotNeed)
	})
	require.PanicsWithValue(t, "internal: slot mask width 2 does not match 3", func() {
		flags := c.appendSideSourceFlags(nil, threeSlotAlignSide, false, 2, firstFlags)
		c.lowerSide(threeSlotAlignSide, twoSlotNeed, "first_side.mem", make([]loweredSource, len(flags)), flags)
	})
	require.PanicsWithValue(t, "internal: slot mask width 1 does not match 2", func() {
		c.narrowMask(twoSlotNeed, repeatBit(trueBit, 1))
	})
	require.PanicsWithValue(t, "internal: slot mask width 1 does not match 2", func() {
		c.orMasks(twoSlotNeed, repeatBit(trueBit, 1), "or")
	})
	require.PanicsWithValue(t, "internal: slot mask width 2 does not match 1", func() {
		c.spreadScalarYield(twoSlotNeed, twoSlotNeed, "align_yielded")
	})

	// Valid width transition when only slot 1 requests the scalar:
	// anyOf narrows width 2 -> 1, and spreadScalarYield spreads width 1 -> 2
	// only to slot 1. Compare llvm.Value handles with ==/!= rather than
	// reflect.DeepEqual, which dereferences opaque C pointers to empty structs.
	entered := c.anyOf(twoSlotNeed)
	require.Equal(t, 1, entered.width)
	require.True(t, entered.at(0) == trueBit)

	spreadAll := c.spreadScalarYield(twoSlotNeed, slotMask{width: 1}, "align_yielded")
	require.Equal(t, 2, spreadAll.width)
	require.True(t, spreadAll.at(0) == falseBit)
	require.True(t, spreadAll.at(1) == trueBit)

	scalarYield := fn.Param(0)
	spreadCond := c.spreadScalarYield(twoSlotNeed, repeatBit(scalarYield, 1), "align_yielded")
	require.Equal(t, 2, spreadCond.width)
	require.True(t, spreadCond.at(0) != spreadCond.at(1))
	require.True(t, spreadCond.at(0).Operand(0) == falseBit)
	require.True(t, spreadCond.at(0).Operand(1) == scalarYield)
	require.True(t, spreadCond.at(1).Operand(0) == trueBit)
	require.True(t, spreadCond.at(1).Operand(1) == scalarYield)

	otherCond := fn.Param(1)
	narrowedUniform := c.narrowMask(repeatBit(scalarYield, 2), repeatBit(otherCond, 2))
	bit, uniform := narrowedUniform.uniformBit()
	require.True(t, uniform)
	require.Equal(t, llvm.And, bit.InstructionOpcode())
	require.True(t, bit.Operand(0) == scalarYield)
	require.True(t, bit.Operand(1) == otherCond)
	require.True(t, narrowedUniform.at(0) == bit)
	require.True(t, narrowedUniform.at(1) == bit)
}

// When only slot 1 of a two-slot selection requests a repeated scalar, the
// scalar is called once inside the side's block, align_need records both
// consumer slots, and align_yielded spreads the scalar's single yield bit
// through each slot's align_needed bit.
func TestPlanRepeatedScalarForSecondSlotOnly(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planSecondSlotScalar", `a, b = Pair(x, y)
    a = x
    b = y

y = Loud(x)
    "called -x"
    y = x
`, `a, b = (Pair(1, 2) > Pair(5, 0) && (Loud(7) > 0)) || Pair(80, 90)
a, b`)

	calls := regexp.MustCompile(`call i64 @\S*Loud\S*\(i64 7\)`).FindAllString(ir, -1)
	require.Len(t, calls, 1, "the repeated scalar must run once")
	require.Contains(t, irBlock(ir, "last_next_if"), calls[0], "the scalar must run inside the last's next block")

	spreads := regexp.MustCompile(`(%align_yielded\d*) = and i1 (%align_needed\d*), (%last_yielded\d*)`).FindAllStringSubmatch(ir, -1)
	require.Len(t, spreads, 2, "each consumer slot must gate the scalar's yield by its own align_needed bit")
	require.NotEqual(t, spreads[0][2], spreads[1][2], "each slot must read its own align_needed bit")
	require.Equal(t, spreads[0][3], spreads[1][3], "both slots must read the scalar's single yield bit")
}

// The per-slot built mask replaces the together flag while keeping cleanup
// distinct between a multi-output call (which builds both slots whenever the
// call ran, freeing both behind one ran branch) and a slotwise operator (which
// builds only needed slots, freeing each behind its own needed branch).
func TestPlanBuiltMaskDistinguishesCallFromOperator(t *testing.T) {
	code := `p, q = PairStr(x, y)
    p = MkStr(x) ⊕ "!"
    q = MkStr(y) ⊕ "!"

s = MkStr(x)
    s = "s-x"
`
	callIR, _ := compileScriptAndCodeIR(t, "planBuiltCall", code, `_, _ = PairStr(3, 1) > PairStr(1, 5) || PairStr(9, 9)`)
	callFallback := irBlock(callIR, "first_fallback_if")
	callStaged := regexp.MustCompile(`store ptr %\S+, ptr (%first_side\.mem\d*),`).FindAllStringSubmatch(callFallback, -1)
	require.Len(t, callStaged, 2, "the fallback call must stage both output strings")
	callRanFlag := irCapture(t, callFallback, `store i1 true, ptr (%first_side_ran\.mem\d*),`)
	callRanBit := irCapture(t, callIR, `(%first_side_ran\d*) = load i1, ptr `+regexp.QuoteMeta(callRanFlag)+`,`)
	callRanBlock := irBlock(callIR, irCapture(t, callIR, `br i1 `+regexp.QuoteMeta(callRanBit)+`, label %(ran_if\d*),`))
	require.Equal(t, 2, strings.Count(callRanBlock, "call void @free(ptr %discard"),
		"the fallback call must free both strings behind its single ran branch")
	for _, m := range callStaged {
		loaded := irCapture(t, callRanBlock, `(%discard\d*) = load ptr, ptr `+regexp.QuoteMeta(m[1])+`,`)
		require.Contains(t, callRanBlock, "call void @free(ptr "+loaded+")",
			"the fallback ran branch must free staged string %s", m[1])
	}

	opIR, _ := compileScriptAndCodeIR(t, "planBuiltOp", code, `_, _ = PairStr(3, 1) > PairStr(1, 5) || (PairStr(9, 9) ⊕ "?")`)
	// Trace each slot of the fallback operator from its slot_need guard through
	// its staged string alloca and needed flag to its matching free block.
	slot0Branch := regexp.MustCompile(`br i1 (%first_failed\d*), label %(slot_need_if\d*), label %(slot_need_cont\d*)`).FindStringSubmatch(irBlock(opIR, "first_fallback_if"))
	require.NotNil(t, slot0Branch, "expected slot 0 guard in fallback")
	slot1Branch := regexp.MustCompile(`br i1 (%first_failed\d*), label %(slot_need_if\d*), label %(slot_need_cont\d*)`).FindStringSubmatch(irBlock(opIR, slot0Branch[3]))
	require.NotNil(t, slot1Branch, "expected slot 1 guard after slot 0")
	require.NotEqual(t, slot0Branch[1], slot1Branch[1], "each operator slot must have its own need bit")

	opStaging := irBlock(opIR, slot1Branch[3])
	require.NotContains(t, opStaging, "first_side_ran.mem", "a slotwise operator must not set a whole-node ran flag")
	slotGuards := [][2]string{
		{slot0Branch[1], slot0Branch[2]},
		{slot1Branch[1], slot1Branch[2]},
	}
	for slot, g := range slotGuards {
		needBit, buildLabel := g[0], g[1]
		slotValMem := irCapture(t, irBlock(opIR, buildLabel), `store ptr %\S+, ptr (%slot_value\.mem\d*),`)
		slotVal := irCapture(t, opStaging, `(%slot_value\d*) = load ptr, ptr `+regexp.QuoteMeta(slotValMem)+`,`)
		stagedMem := irCapture(t, opStaging, `store ptr `+regexp.QuoteMeta(slotVal)+`, ptr (%first_side\.mem\d*),`)
		slotFlag := irCapture(t, opStaging, `store i1 `+regexp.QuoteMeta(needBit)+`, ptr (%first_side_ran_slot\.mem\d*),`)
		slotBit := irCapture(t, opIR, `(%first_side_ran_slot\d*) = load i1, ptr `+regexp.QuoteMeta(slotFlag)+`,`)
		ranBlock := irBlock(opIR, irCapture(t, opIR, `br i1 `+regexp.QuoteMeta(slotBit)+`, label %(ran_if\d*),`))
		require.Equal(t, 1, strings.Count(ranBlock, "call void @free(ptr %discard"),
			"slot %d's ran branch must free only one string", slot)
		loaded := irCapture(t, ranBlock, `(%discard\d*) = load ptr, ptr `+regexp.QuoteMeta(stagedMem)+`,`)
		require.Contains(t, ranBlock, "call void @free(ptr "+loaded+")",
			"slot %d's ran branch must free its own staged string %s", slot, stagedMem)
	}
}

// Plan §3, §12: checks-first lowering and last-use releases across
// arithmetic reads, borrowed string selections, nested index/matrix
// reads, range bounds, mixed-slot checks, and failing-first selection ordering.
func TestPlanGoldenChecksFirst(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	plans := compileScriptPlans(t, ctx, "planChecksFirst", `a, b = Pair(x, y)
    a = x
    b = y

p, q = PairStr(x, y)
    p = MkStr(x) ⊕ "!"
    q = MkStr(y) ⊕ "!"

s = MkStr(x)
    s = "s-x"

y = Loud(x)
    "called -x"
    y = x
`, `a = [0 2]
b = [4 5]
ids = [0 1]
idx = [5]
sarr = ["a" "b"]
mat = [
    "p" "q"
    "r" "s"
]
i = 0
j = 9
m = 1
x = 99
x = (10 ÷ a[i]) + (20 ÷ b[j])
s = "init" ⊕ "!"
s
s = ((sarr[i] ⊕ "!") > "a") || MkStr(m)
s
s = (sarr[i] > sarr[j]) || MkStr(m)
v = 0
v = a[ids[Loud(0)] + 1]
r = 0:3
r = Loud(1):idx[9]
mx, my = "k0" ⊕ "!", "k1" ⊕ "!"
mx, my = Pair(1, 2) > Pair(5, 0) && (PairStr(3, 1) > sarr[i])
c = 7
c = (((1 > 9) || Loud(2)) + ((1 > 2) && 1)) > 0
d = 7
d = (((1 > 0) && Loud(1)) + ((a[i] + Loud(2)) && Loud(3))) > 0
cell = "c0" ⊕ "!"
cell = mat[i][j]
p, q = Pair(1, 2) > 1 || (a[j] || 9) > a[i]
x, s, v, r, mx, my, c, d, cell, p, q`)

	bySource := make(map[string]*pir.AssignPlan, len(plans))
	for _, p := range plans {
		bySource[p.Source] = p
	}

	require.Equal(t, `assign x
    source
        x = (10 ÷ a[i]) + (20 ÷ b[j])

    execute
        %t0 = eval I64 a[i] [on-oob=skip]
        %t1 = eval I64 b[j] [on-oob=skip]
        %t2 = eval I64 (10 ÷ %t0) + (20 ÷ %t1)

    commit
        x = %t2 [on-skip=keep]
`, bySource[`x = (10 ÷ a[i]) + (20 ÷ b[j])`].Render(true))

	require.Equal(t, `assign s
    source
        s = ((sarr[i] ⊕ "!") > "a") || MkStr(m)

    execute
        %t0 =
            first Str
                %t1 = eval borrowed Str sarr[i] [on-oob=fallback]
                %t2 = check owned Str (%t1 ⊕ "!") > "a"
                drop %t2 [on-fallback]
            fallback
                %t3 = eval owned Str MkStr(m)

    commit
        s = %t0 [move]

    release
        drop s [replaced]
`, bySource[`s = ((sarr[i] ⊕ "!") > "a") || MkStr(m)`].Render(true))

	require.Equal(t, `assign s
    source
        s = (sarr[i] > sarr[j]) || MkStr(m)

    execute
        %t0 =
            first Str
                %t1 = eval borrowed Str sarr[i] [on-oob=fallback]
                %t2 = eval borrowed Str sarr[j] [on-oob=fallback]
                %t3 = check borrowed Str %t1 > %t2
            fallback
                %t4 = eval owned Str MkStr(m)

    commit
        s = %t0 [copy %t3] [move %t4]

    release
        drop s [replaced]
`, bySource[`s = (sarr[i] > sarr[j]) || MkStr(m)`].Render(true))

	require.Equal(t, `assign v
    source
        v = a[ids[Loud(0)] + 1]

    execute
        %t0 = eval I64 ids[Loud(0)] [on-oob=skip]
        %t1 = eval I64 a[(%t0 + 1)] [on-oob=skip]

    commit
        v = %t1 [on-skip=keep]
`, bySource[`v = a[ids[Loud(0)] + 1]`].Render(true))

	require.Equal(t, `assign r
    source
        r = Loud(1):idx[9]

    execute
        %t0 = eval I64 idx[9] [on-oob=skip]
        %t1 = eval I64:I64:I64 Loud(1):%t0

    commit
        r = %t1 [on-skip=keep]
`, bySource[`r = Loud(1):idx[9]`].Render(true))

	require.Equal(t, `assign mx, my
    source
        mx, my = Pair(1, 2) > Pair(5, 0) && (PairStr(3, 1) > sarr[i])

    execute
        %t0 =
            last Str, Str
                %t1 = check I64, I64 Pair(1, 2) > Pair(5, 0)
            next
                %t2 = eval borrowed Str sarr[i] [on-oob=skip]
                %t3 = check owned Str, owned Str PairStr(3, 1) > %t2
                drop %t3#0 [on-skip]
                drop %t3#1 [on-skip]
                drop %t3#0 [unneeded]
                drop %t3#1 [unneeded]

    commit
        mx = %t0#0 [move] [on-skip=keep]
        my = %t0#1 [move] [on-skip=keep]

    release
        drop mx [replaced]
        drop my [replaced]
`, bySource[`mx, my = Pair(1, 2) > Pair(5, 0) && (PairStr(3, 1) > sarr[i])`].Render(true))

	// The check takes the && apart (plan §3, §12): its test, 1 > 2, runs
	// before the non-failing || and suppresses Loud(2), and its final side
	// stands in its place as the check's own work.
	require.Equal(t, `assign c
    source
        c = (((1 > 9) || Loud(2)) + ((1 > 2) && 1)) > 0

    execute
        %t0 = check I64 1 > 2
        %t1 =
            first I64
                %t2 = check I64 1 > 9
            fallback
                %t3 = eval I64 Loud(2)
        %t4 = check I64 (%t1 + (%t0 && 1)) > 0

    commit
        c = %t4 [on-skip=keep]
`, bySource[`c = (((1 > 9) || Loud(2)) + ((1 > 2) && 1)) > 0`].Render(true))

	// A side before the final one that is no selection itself is the check's
	// own work, which runs Loud(2) after Loud(1), and its read is one of the
	// check's selections.
	require.Equal(t, `assign d
    source
        d = (((1 > 0) && Loud(1)) + ((a[i] + Loud(2)) && Loud(3))) > 0

    execute
        %t0 = check I64 1 > 0
        %t1 = eval I64 a[i] [on-oob=skip]
        %t2 = check I64 ((%t0 && Loud(1)) + ((%t1 + Loud(2)) && Loud(3))) > 0

    commit
        d = %t2 [on-skip=keep]
`, bySource[`d = (((1 > 0) && Loud(1)) + ((a[i] + Loud(2)) && Loud(3))) > 0`].Render(true))

	require.Equal(t, `assign cell
    source
        cell = mat[i][j]

    execute
        %t0 = eval borrowed [Str] mat[i] [on-oob=skip]
        %t1 = eval borrowed Str %t0[j] [on-oob=skip]

    commit
        cell = %t1 [copy] [on-skip=keep]

    release
        drop cell [replaced]
`, bySource[`cell = mat[i][j]`].Render(true))

	// In the repeated side, the read and the nested || are two nodes that
	// bind four IDs before the check, so the align names %t6, not %t4.
	require.Equal(t, `assign p, q
    source
        p, q = Pair(1, 2) > 1 || (a[j] || 9) > a[i]

    execute
        %t0 =
            first I64, I64
                %t1 = check I64, I64 Pair(1, 2) > 1
            fallback
                %t2 = eval I64 a[i] [on-oob=skip]
                %t3 =
                    first I64
                        %t4 = eval I64 a[j] [on-oob=fallback]
                    fallback
                        %t5 = eval I64 9
                %t6 = check I64 %t3 > %t2
                %t7 = align I64, I64 %t6

    commit
        p = %t0#0 [on-skip=zero]
        q = %t0#1 [on-skip=zero]
`, bySource[`p, q = Pair(1, 2) > 1 || (a[j] || 9) > a[i]`].Render(true))
}

// Plan §12, §16 Step 6: for `s = ((sarr[i] ⊕ "!") > "a") || MkStr(m)`:
//   - On OOB: reads no element, allocates no empty string, skips
//     str_concat, and goes straight to MkStr(m).
//   - On failed comparison: frees the concatenation before calling MkStr(m),
//     and nothing else, since the element is borrowed.
func TestPlanCheckedConcatFallbackIR(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planCheckedConcatFallback", `s = MkStr(x)
    s = "s-x"
`, `sarr = ["a" "b"]
i = 0
m = 7
s = "init" ⊕ "!"
s
s = ((sarr[i] ⊕ "!") > "a") || MkStr(m)
s`)

	// Only arr_get_if borrows the element. Out of bounds, the path from the
	// bounds check to the fallback's branch doesn't read it and calls nothing:
	// no empty string, no str_concat, no free.
	require.Contains(t, irBlock(ir, "arr_get_if"), "load ptr, ptr %array_element_ptr")
	oob := irFalsePath(t, ir, "%idx_in_bounds")
	require.NotContains(t, oob, "%array_element")
	require.NotContains(t, oob, "call ")
	require.Contains(t, oob, "br i1 %first_failed, label %first_fallback_if,")

	// Concatenation, comparison and inline skip_free all run inside sel_if
	// (in-bounds path only), strictly before first_fallback_if.
	selIf := irBlock(ir, "sel_if")
	require.Contains(t, selIf, "call ptr @str_concat(")
	require.Contains(t, selIf, "call i32 @strcmp(")
	skipFreeLabel := irCapture(t, selIf, `br i1 %check_failed\d*, label %(skip_free_if\d*),`)
	skipFreeCont := irCapture(t, selIf, `br i1 %check_failed\d*, label %`+regexp.QuoteMeta(skipFreeLabel)+`, label %(skip_free_cont\d*)`)
	concatFreeBlock := irBlock(ir, skipFreeLabel)
	require.Contains(t, concatFreeBlock, "call void @free(ptr ")

	// After skip_free_cont, sel_if exits into sel_cont -> first_fallback_if
	// without freeing the borrowed element.
	afterSkipFree := irBlock(ir, skipFreeCont)
	require.NotContains(t, afterSkipFree, "call void @free(")
	require.Contains(t, afterSkipFree, "br label %sel_cont")

	fallback := irBlock(ir, "first_fallback_if")
	require.Contains(t, fallback, "MkStr")
	require.NotContains(t, ir, "ran_if:")
}

// Plan §8, §16 Step 6: in `s = (sarr[i] > "a") || h` the read borrows its
// element, so the statement releases only s's old value and allocates only
// the copy into s where a side lands: nothing out of bounds, nothing where the
// comparison fails, nothing for the fallback.
func TestPlanBorrowedElementAllocatesOnlyTheCopy(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc := compileScript(t, ctx, "planBorrowedElement", "", `sarr = ["x" "a"]
h = "h" ⊕ "!"
i = 0
s = "old" ⊕ "!"
s
s = (sarr[i] > "a") || h
s, h`)
	plans := assignPlans(sc.Compiler.Plans[0])
	require.Equal(t, `assign s
    source
        s = (sarr[i] > "a") || h

    execute
        %t0 =
            first Str
                %t1 = eval borrowed Str sarr[i] [on-oob=fallback]
                %t2 = check borrowed Str %t1 > "a"
            fallback
                %t3 = eval borrowed Str h

    commit
        s = %t0 [copy]

    release
        drop s [replaced]
`, plans[len(plans)-1].Render(true))

	ir := sc.Compiler.GenerateIR()
	fetch := irBlock(ir, "arr_get_if")
	require.Contains(t, fetch, "load ptr, ptr %array_element_ptr")
	require.NotContains(t, fetch, "call ", "the read must only borrow the element")
	require.NotContains(t, irFalsePath(t, ir, "%idx_in_bounds"), "call ")
	selIf := irBlock(ir, "sel_if")
	require.Contains(t, selIf, "call i32 @strcmp(")
	require.Equal(t, 1, strings.Count(selIf, "call "), "the comparison must build and free nothing")
	require.NotContains(t, irBlock(ir, "first_fallback_if"), "call ")
	for _, landing := range []string{"assign_write_if", "assign_write_else"} {
		block := irBlock(ir, landing)
		value := irCapture(t, block, `(%commit_value\d*) = load ptr`)
		require.Equal(t, 1, strings.Count(block, "call "), "%s must only copy into s", landing)
		require.Contains(t, block, "call ptr @strdup(ptr "+value+")")
	}
}

// Nested reads reuse split selections recursively inside array indices and
// range bounds: `a[ids[Loud(0)] + 1]` calls Loud once, and `Loud(1):idx[9]`
// checks idx[9] before calling Loud(1).
func TestPlanNestedReadReusesSelectionIR(t *testing.T) {
	code := `y = Loud(x)
    "called -x"
    y = x
`
	idxIR, _ := compileScriptAndCodeIR(t, "planNestedIndex", code, `a = [10 20 30]
ids = [0 1]
v = 0
v = a[ids[Loud(0)] + 1]
v`)
	calls := regexp.MustCompile(`call i64 @\S*Loud\S*\(i64 0\)`).FindAllString(idxIR, -1)
	require.Len(t, calls, 1, "ids[Loud(0)] must be evaluated once and reused inside a[... + 1]")
	require.Contains(t, irBlock(idxIR, "sel_if"), "add i64 ")

	rangeIR, _ := compileScriptAndCodeIR(t, "planRangeRead", code, `idx = [5]
r = 0:3
r = Loud(1):idx[9]
r`)
	require.Contains(t, irBlock(rangeIR, "sel_if"), "Loud", "Loud(1) must run only inside sel_if after idx[9] succeeds")
}

// In `x = ((1 + 2) + a[0]) > 0` the add with a[0] runs slot by slot, but
// `1 + 2`, which the statement already knows holds no selection, compiles
// whole: its folded 3 meets a[0]'s value directly, not through a slot.
func TestPlanOperandWithoutSelectionIR(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planOperandWithoutSelection", "", `a = [1 2]
x = 7
x = ((1 + 2) + a[0]) > 0
x`)
	require.Contains(t, irBlock(ir, "sel_if"), "add i64 3, %")
}

// In `x = ((a[9] || a[1]) && 7) > 5` the check only tests the || that its &&
// reads first: the first runs for its outcome alone, and no select builds the
// value nothing reads, though its sides' types match and that value builds.
func TestPlanTestedSelectionIR(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planTestedSelection", "", `a = [3 4]
x = 2
x = ((a[9] || a[1]) && 7) > 5
x`)
	require.Contains(t, ir, "%first_tested = ")
	require.NotContains(t, ir, "whole_select")
}

// BenchmarkCompileReadChain compiles `x = (a[0] + … + a[0]) > 0`, its string
// twin, `x = (a[0] > "a" && … && a[0])`, whose && tests every string it reads
// but the last, and `_ = (a[0] > "a" || … || a[0])`, which discards every
// string it reads, for growing chains, to show how compile time and
// allocations grow with the reads. The Owned chains read (a ⊕ ["w"])[0], a
// temporary array's element, which each read copies and the plan then drops.
func BenchmarkCompileReadChain(b *testing.B) {
	chains := []struct{ name, setup, target, read, op, tail string }{
		{"I64", "a = [1 2]\nx = 7\n", "x", "a[0]", " + ", " > 0"},
		{"Str", "a = [\"p\" \"q\"]\nx = \"z\"\n", "x", "a[0]", " ⊕ ", ` > "a"`},
		{"And", "a = [\"p\" \"q\"]\nx = \"z\"\n", "x", "a[0]", ` > "a" && `, ""},
		{"Or", "a = [\"p\" \"q\"]\nx = \"z\"\n", "_", "a[0]", ` > "a" || `, ""},
		{"OwnedStr", "a = [\"p\" \"q\"]\nx = \"z\"\n", "x", `(a ⊕ ["w"])[0]`, " ⊕ ", ` > "a"`},
		{"OwnedAnd", "a = [\"p\" \"q\"]\nx = \"z\"\n", "x", `(a ⊕ ["w"])[0]`, ` > "a" && `, ""},
		{"OwnedOr", "a = [\"p\" \"q\"]\nx = \"z\"\n", "_", `(a ⊕ ["w"])[0]`, ` > "a" || `, ""},
	}
	for _, chain := range chains {
		for _, n := range []int{1024, 2048, 4096, 8192} {
			reads := strings.Repeat(chain.read+chain.op, n-1) + chain.read
			script := chain.setup + chain.target + " = (" + reads + ")" + chain.tail + "\nx"
			b.Run(fmt.Sprintf("%s/%d", chain.name, n), func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					compileBenchScript(b, script)
				}
			})
		}
	}
}

// BenchmarkCompileNestedReads compiles `x = a[a[… a[0] …]]`, and its twin with a
// second read beside each index, for growing depths, to show how compile time
// and allocations grow with the depth.
func BenchmarkCompileNestedReads(b *testing.B) {
	for _, nest := range []struct{ name, shut string }{{"One", "]"}, {"Two", " + a[0]]"}} {
		for _, n := range []int{256, 512, 1024, 2048} {
			script := "a = [0 1]\nx = 7\nx = " + strings.Repeat("a[", n) + "0" + strings.Repeat(nest.shut, n) + "\nx"
			b.Run(fmt.Sprintf("%s/%d", nest.name, n), func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					compileBenchScript(b, script)
				}
			})
		}
	}
}

// BenchmarkRenderReadChain prints the expanded plans of the && and || chains
// BenchmarkCompileReadChain compiles, the Owned ones with a drop for each side,
// to show how printing time grows with the sides. The I64 chain prints no
// drops, and the OwnedStr chain prints, after each read, the exit drops of
// every read before it, so its output alone grows quadratically.
func BenchmarkRenderReadChain(b *testing.B) {
	chains := []struct{ name, setup, target, read, op string }{
		{"And", "a = [\"p\" \"q\"]\nx = \"z\"\n", "x", "a[0]", ` > "a" && `},
		{"Or", "a = [\"p\" \"q\"]\nx = \"z\"\n", "_", "a[0]", ` > "a" || `},
		{"OwnedAnd", "a = [\"p\" \"q\"]\nx = \"z\"\n", "x", `(a ⊕ ["w"])[0]`, ` > "a" && `},
		{"OwnedOr", "a = [\"p\" \"q\"]\nx = \"z\"\n", "_", `(a ⊕ ["w"])[0]`, ` > "a" || `},
	}
	for _, chain := range chains {
		for _, n := range []int{1024, 2048, 4096, 8192} {
			reads := strings.Repeat(chain.read+chain.op, n-1) + chain.read
			plans := assignPlans(compileBenchScript(b, chain.setup+chain.target+" = ("+reads+")\nx")[0])
			plan := plans[len(plans)-1]
			b.Run(fmt.Sprintf("%s/%d", chain.name, n), func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					plan.Render(true)
				}
			})
		}
	}
}

// compileBenchScript runs the full script pipeline on script, as compileScript
// does with no code, and returns the plans it recorded, which hold no LLVM
// values and so outlive its context. Disposing the context leaves the
// compilers' builders, so it disposes them too.
func compileBenchScript(b *testing.B, script string) [][]pir.Plan {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "readChain", "", ast.NewCode())
	defer cc.Compiler.builder.Dispose()
	require.Empty(b, cc.Compile())

	p := parser.NewScriptParser(lexer.New("readChain.spt", script))
	program := p.Parse()
	require.Empty(b, p.Errors())
	sc := NewScriptCompiler(ctx, "readChain", program, cc)
	defer sc.Compiler.builder.Dispose()
	require.Empty(b, sc.Compile())
	return sc.Compiler.Plans
}

// For `cell = (mat ⊕ mat)[i][j]` over `[[Str]]`, whose rows no binding owns, an
// OOB outer index allocates and frees zero rows; an in-bounds outer index
// copies the row inside arr_get_if, indexes it inside sel_if, and frees the row
// once inside sel_if whether j hits or misses.
func TestPlanMatrixReadStagingIR(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planMatrixRead", "", `mat = [
    "p" "q"
    "r" "s"
]
i = 0
j = 9
cell = "c0" ⊕ "!"
cell = (mat ⊕ mat)[i][j]
cell`)
	require.Contains(t, irBlock(ir, "arr_get_if"), "call ptr @arr_str_copy(", "row allocation must happen only inside arr_get_if")
	selIf := irBlock(ir, "sel_if")
	require.Contains(t, selIf, "load i64, ptr %array_len_ptr")
	require.NotContains(t, selIf, "%array_element")
	innerGetIf := irCapture(t, selIf, `br i1 %idx_in_bounds\d*, label %(arr_get_if\d*),`)
	innerGetCont := irCapture(t, selIf, `br i1 %idx_in_bounds\d*, label %`+regexp.QuoteMeta(innerGetIf)+`, label %(arr_get_cont\d*)`)
	require.Contains(t, irBlock(ir, innerGetIf), "call ptr @strdup(ptr %array_element")
	require.Equal(t, 1, strings.Count(irBlock(ir, innerGetCont), "call void @arr_str_free("), "owned row must be freed once inside sel_if whether j hits or misses")
}

// For `mx, my = Pair(1, 2) > Pair(5, 0) && (PairStr(3, 1) > sarr[i])`, the
// bounds check on sarr[i] runs before PairStr(3, 1); an OOB read skips the
// call and all releases, while an in-bounds read runs PairStr once and frees
// its unneeded slot inline inside sel_if.
func TestPlanMixedSlotCheckReadIR(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "planMixedSlotCheckRead", `a, b = Pair(x, y)
    a = x
    b = y

p, q = PairStr(x, y)
    p = MkStr(x) ⊕ "!"
    q = MkStr(y) ⊕ "!"

s = MkStr(x)
    s = "s-x"
`, `sarr = ["a" "b"]
i = 0
mx, my = "k0" ⊕ "!", "k1" ⊕ "!"
mx, my = Pair(1, 2) > Pair(5, 0) && (PairStr(3, 1) > sarr[i])
mx, my`)
	nextBlock := irBlock(ir, "last_next_if")
	require.Contains(t, nextBlock, "load i64, ptr %array_len_ptr")
	require.NotContains(t, nextBlock, "PairStr", "PairStr must not run before sarr[i] bounds check succeeds")
	selIf := irBlock(ir, "sel_if")
	require.Contains(t, selIf, "PairStr", "PairStr must run inside sel_if once sarr[i] is in bounds")
	require.Contains(t, ir, "unneeded_if", "unneeded slot must be released inline")
	require.Contains(t, ir, "skip_free_if", "failed slot must be released inline")
}

// Plan §12: where a read fails, the reads before it that its reader leaves
// unread are freed in the order the expanded plan prints their drops after it,
// a comparison's taken left operand first and the rest newest first. Each read
// indexes a temporary array, so it copies its element.
func TestPlanExitDropsFollowLoweringIR(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cases := []struct {
		stmt string
		want []string
	}{
		{`s = (a ⊕ ["w"])[0] ⊕ (a ⊕ ["w"])[1] ⊕ (a ⊕ ["w"])[9]`, []string{"%t1", "%t0"}},
		{`s = (a ⊕ ["w"])[0] > ((a ⊕ ["w"])[1] ⊕ (a ⊕ ["w"])[2] ⊕ (a ⊕ ["w"])[9])`, []string{"%t0", "%t2", "%t1"}},
	}
	for i, tc := range cases {
		sc := compileScript(t, ctx, fmt.Sprintf("planExitDrops%d", i), "", `a = ["x" "y" "z"]
s = "old" ⊕ "!"
`+tc.stmt+`
s`)
		plans := assignPlans(sc.Compiler.Plans[0])
		plan := plans[len(plans)-1]
		require.Equal(t, tc.stmt, plan.Source)
		rendered := plan.Render(true)
		_, afterRead, found := strings.Cut(rendered, `(a ⊕ ["w"])[9] [on-oob=skip]`+"\n")
		require.True(t, found, "no read of (a ⊕ [\"w\"])[9] in\n%s", rendered)
		var printed []string
		for _, line := range strings.Split(afterRead, "\n") {
			ref, isDrop := strings.CutPrefix(strings.TrimSpace(line), "drop ")
			if !isDrop {
				break
			}
			printed = append(printed, strings.TrimSuffix(ref, " [on-skip]"))
		}
		require.Equal(t, tc.want, printed, "drops printed after (a ⊕ [\"w\"])[9] in\n%s", rendered)

		ir := sc.Compiler.GenerateIR()
		reads := regexp.MustCompile(`(%t\d+) = eval owned Str \(a ⊕ \["w"\]\)\[\d\]`).FindAllStringSubmatch(rendered, -1)
		loads := regexp.MustCompile(`(%_load\d*) = load ptr, ptr %arr_get\.mem`).FindAllStringSubmatch(ir, -1)
		require.Len(t, loads, len(reads), "one load per read in\n%s", ir)
		readOf := make(map[string]string, len(loads))
		for k, load := range loads {
			readOf[load[1]] = reads[k][1]
		}
		bits := regexp.MustCompile(`(%idx_in_bounds\d*) = icmp`).FindAllStringSubmatch(ir, -1)
		lastReadFails := irFalsePath(t, ir, bits[len(bits)-1][1])
		var freed []string
		for _, free := range regexp.MustCompile(`call void @free\(ptr (%[\w.]+)\)`).FindAllStringSubmatch(lastReadFails, -1) {
			freed = append(freed, readOf[free[1]])
		}
		require.Equal(t, tc.want, freed, "frees where (a ⊕ [\"w\"])[9] fails in\n%s", ir)
	}
}

// irFalsePath returns the instructions run where cond is false: from the false
// edge of the first branch on cond in ir, following each unconditional branch
// and each later branch on cond by its false edge, through the first block
// that branches on anything else.
func irFalsePath(t *testing.T, ir, cond string) string {
	t.Helper()
	onCond := `br i1 ` + regexp.QuoteMeta(cond) + `, label %[\w.]+, label %([\w.]+)`
	jump := regexp.MustCompile(`br label %([\w.]+)`)
	condJump := regexp.MustCompile(onCond)

	var path strings.Builder
	label := irCapture(t, ir, onCond)
	for {
		block := irBlock(ir, label)
		path.WriteString(block)
		next := jump.FindStringSubmatch(block)
		if next == nil {
			next = condJump.FindStringSubmatch(block)
		}
		if next == nil {
			return path.String()
		}
		label = next[1]
	}
}

// irCapture returns what the one group of pattern captures at its first match
// in text.
func irCapture(t *testing.T, text, pattern string) string {
	t.Helper()
	match := regexp.MustCompile(pattern).FindStringSubmatch(text)
	require.NotNil(t, match, "expected a match for %s", pattern)
	return match[1]
}

// irBlock returns the instructions of the basic block labelled label in ir,
// one per line: those after its label, up to the blank line or the closing
// brace that ends it.
func irBlock(ir, label string) string {
	_, rest, _ := strings.Cut(ir, "\n"+label+":")
	var b strings.Builder
	for _, line := range strings.Split(rest, "\n")[1:] {
		if line == "" || line == "}" {
			break
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}
