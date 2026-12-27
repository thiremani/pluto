package compiler

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/lexer"
	"github.com/thiremani/pluto/parser"
	"github.com/thiremani/pluto/token"
	"tinygo.org/x/go-llvm"
)

func linkCodeModuleForTest(t *testing.T, ctx llvm.Context, dst, src llvm.Module) {
	t.Helper()

	codeBuffer := llvm.WriteBitcodeToMemoryBuffer(src)
	codeClone, err := ctx.ParseIR(codeBuffer)
	require.NoError(t, err, "clone code module")
	require.NoError(t, llvm.LinkModules(dst, codeClone), "link code module")
}

func compileScriptAndCodeIR(t *testing.T, moduleName, codeSrc, scriptSrc string) (scriptIR string, codeIR string) {
	t.Helper()

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc, cc := compileScriptAndCode(t, ctx, moduleName, codeSrc, scriptSrc)
	return sc.Compiler.GenerateIR(), cc.Compiler.GenerateIR()
}

// compileScriptAndCode compiles codeSrc, and scriptSrc linked against it, in
// ctx, requiring both modules to verify.
func compileScriptAndCode(t *testing.T, ctx llvm.Context, moduleName, codeSrc, scriptSrc string) (*ScriptCompiler, *CodeCompiler) {
	t.Helper()

	codeAST := ast.NewCode()
	if strings.TrimSpace(codeSrc) != "" {
		codeAST = mustParseCode(t, codeSrc)

	}

	cc := NewCodeCompiler(ctx, moduleName, "", codeAST)
	require.Empty(t, cc.Compile())
	require.NoError(t, llvm.VerifyModule(cc.Compiler.Module, llvm.ReturnStatusAction), "code module must verify")
	program := mustParseScript(t, scriptSrc)

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	if strings.TrimSpace(codeSrc) != "" {
		linkCodeModuleForTest(t, ctx, sc.Compiler.Module, cc.Compiler.Module)
	}
	errs := sc.Compile()
	require.Empty(t, errs)
	require.NoError(t, llvm.VerifyModule(sc.Compiler.Module, llvm.ReturnStatusAction), "script module must verify")

	return sc, cc
}

// optimizedMainIR compiles scriptSrc against codeSrc, runs LLVM's O3 pipeline
// over the script module and returns its main function's IR.
func optimizedMainIR(t *testing.T, moduleName, codeSrc, scriptSrc string) string {
	t.Helper()

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	sc, _ := compileScriptAndCode(t, ctx, moduleName, codeSrc, scriptSrc)
	pbo := llvm.NewPassBuilderOptions()
	defer pbo.Dispose()
	require.NoError(t, sc.Compiler.Module.RunPasses("default<O3>", llvm.TargetMachine{}, pbo), "optimize the script module")
	return sc.Compiler.Module.NamedFunction("main").String()
}

func TestEmittedIRIsDeterministic(t *testing.T) {
	script := `alpha = "a" ⊕ "1"
bravo = "b" ⊕ "2"
charlie = "c" ⊕ "3"
delta = "d" ⊕ "4"
echo = "e" ⊕ "5"
foxtrot = "f" ⊕ "6"
golf = "g" ⊕ "7"
hotel = "h" ⊕ "8"
"-alpha -bravo -charlie -delta -echo -foxtrot -golf -hotel"`

	want, _ := compileScriptAndCodeIR(t, "deterministic_ir", "", script)
	lastBindingCleanup := strings.Index(want, "call void @free(ptr %str_concat_result7)")
	firstBindingCleanup := strings.Index(want, "call void @free(ptr %str_concat_result)")
	require.NotEqual(t, -1, lastBindingCleanup)
	require.NotEqual(t, -1, firstBindingCleanup)
	require.Less(t, lastBindingCleanup, firstBindingCleanup)
	for range 10 {
		got, _ := compileScriptAndCodeIR(t, "deterministic_ir", "", script)
		require.Equal(t, want, got)
	}
}

func TestUnmovedMasksAreFreedLastFirst(t *testing.T) {
	code := `y = TwoMasks(a, b, n)
    y = 7
    y = (a > 1)[0] + (b > 2)[0] + (n > 3)`
	script := `r = TwoMasks([1 2 3], [4 5 6], 2)
r`

	want, _ := compileScriptAndCodeIR(t, "mask_cleanup_order", code, script)
	var body string
	for _, fn := range strings.Split(want, "\ndefine ") {
		if strings.Contains(strings.SplitN(fn, "\n", 2)[0], "TwoMasks") {
			body = fn
		}
	}
	falseArm := strings.Index(body, "\ncond_else:")
	require.NotEqual(t, -1, falseArm, "expected the failed condition's cleanup block")
	frees := regexp.MustCompile(`call void @arr_i64_free\(ptr (%arr_new\d*)\)`).FindAllStringSubmatch(body[falseArm:], 2)
	require.Len(t, frees, 2)
	require.NotEqual(t, "%arr_new", frees[0][1], "the failed condition frees its masks last first, as scopes free bindings")
	require.Equal(t, "%arr_new", frees[1][1])
	for range 10 {
		got, _ := compileScriptAndCodeIR(t, "mask_cleanup_order", code, script)
		require.Equal(t, want, got)
	}
}

func TestStatementAndShortCircuits(t *testing.T) {
	script := `den = 1:3
out = den < 0 && (10 ÷ den) > 1 7
out`

	ir, _ := compileScriptAndCodeIR(t, "stmt_and_short_circuit", "", script)
	rhsLabel := strings.Index(ir, "stmt_and_rhs:")
	falseLabel := strings.Index(ir, "stmt_and_false:")
	guard := strings.Index(ir, "%div_is_zero")
	require.NotEqual(t, -1, rhsLabel, "expected a short-circuit RHS block")
	require.NotEqual(t, -1, falseLabel, "expected a short-circuit false block")
	require.NotEqual(t, -1, guard, "expected the second condition's division guard")
	require.Less(t, rhsLabel, guard, "the second condition must be emitted inside the lazy RHS block")
	require.Less(t, guard, falseLabel, "the second condition must not escape the lazy RHS block")
}

func TestOneSlotSideRunsOnlyWhereASlotNeedsIt(t *testing.T) {
	code := `a, b = Pair(x, y)
    a = x
    b = y`
	// Every result slot fails before the side, so its concatenation is dead.
	cases := []struct {
		name, script string
	}{
		{"OneSlotStatement", `s = "z"
x = "p"
x = ("a" > "y") ⊕ (((s > "a") ⊕ "!") || "m")
x`},
		{"OneSlotBesideTwo", `s = "z"
x, y = "p", "q"
x, y = (Pair("a", "b") > "y") ⊕ (((s > "a") ⊕ "!") || "m")
x, y`},
		{"RepeatedOrSide", `s = "z"
x, y = "p", "q"
x, y = (Pair("a", "b") > "y") ⊕ (((s > "a") ⊕ "!") || Pair("m", "n"))
x, y`},
		{"ConditionBeforeTwoSlots", `s = "z"
x, y = 4, 4
x, y = (Pair(0, 0) > 0) + (((s > "a") ⊕ "!") && Pair(7, 8))
x, y`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NotContains(t, optimizedMainIR(t, "unneeded_side", code, tc.script), "@str_concat(")
		})
	}
}

func TestRepeatedOperandBuildsOnce(t *testing.T) {
	code := `a, b = Pair(x, y)
    a = x
    b = y`
	// "z" ⊕ "!" feeds both slots: it is built once where either slot runs and
	// never where neither does, and each slot then builds its own concatenation.
	cases := []struct {
		name, script string
		concats      int
	}{
		{"Statement", `s = "z"
x, y = "p", "q"
x, y = (((s > "a") ⊕ "!") ⊕ Pair("l", "r")) ⊕ "."
x, y`, 5},
		{"OrSide", `s = "z"
x, y = (((s > "a") ⊕ "!") ⊕ Pair("l", "r")) || Pair("m", "n")
x, y`, 3},
		{"TestedSide", `s = "z"
x, y = 4, 4
x, y = (((s > "a") ⊕ "!") ⊕ Pair("l", "r")) && Pair(7, 8)
x, y`, 3},
		{"TwoRepeatedOperands", `s = "z"
x, y = "p", "q"
x, y = (((s > "a") ⊕ "!") ⊕ Pair("l", "r")) ⊕ ((s > "b") ⊕ "?")
x, y`, 6},
		{"StatementNoSlotNeeds", `s = "z"
x, y = "p", "q"
x, y = (Pair("a", "b") > "y") ⊕ (((s > "a") ⊕ "!") ⊕ Pair("l", "r"))
x, y`, 0},
		{"OrSideNoSlotNeeds", `s = "z"
x, y = "p", "q"
x, y = (Pair("a", "b") > "y") ⊕ ((((s > "a") ⊕ "!") ⊕ Pair("l", "r")) || Pair("m", "n"))
x, y`, 0},
		{"TestedSideNoSlotNeeds", `s = "z"
x, y = 4, 4
x, y = (Pair(0, 0) > 0) + ((((s > "a") ⊕ "!") ⊕ Pair("l", "r")) && Pair(7, 8))
x, y`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ir := optimizedMainIR(t, "repeated_operand", code, tc.script)
			require.Equal(t, tc.concats, strings.Count(ir, "@str_concat("))
		})
	}
}

func TestUnbuiltRepeatedOperandAllocatesNothing(t *testing.T) {
	code := `a, b = Pair(x, y)
    a = x
    b = y`
	// The cache of "z" ⊕ "!" is written only in a build, where a slot first
	// reads it, and released only where one was built: where neither slot
	// runs, as here, nothing stands in for it, whatever a placeholder's literal
	// or allocator would be.
	script := `ws = ["zz"]
t = ws[0] || "y"
s = "z"
x, y = "p", "q"
x, y = (Pair("a", "b") > t) ⊕ (((s > "a") ⊕ "!") ⊕ Pair("l", "r"))
x, y`
	ir, _ := compileScriptAndCodeIR(t, "unbuilt_repeated_operand", code, script)
	builds := 0
	for _, block := range strings.Split(ir, "\n\n") {
		for _, line := range strings.Split(block, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "store ") || !strings.Contains(line, "ptr %repeated.mem") {
				continue
			}
			require.True(t, strings.HasPrefix(block, "repeated_build_if"), "cache written outside a build: %s", line)
			builds++
		}
	}
	require.Positive(t, builds)

	releases := 0
	for _, line := range strings.Split(ir, "\n") {
		if !strings.Contains(line, "label %repeated_release_if") {
			continue
		}
		labels := strings.Split(line, "label %")
		require.Len(t, labels, 3, "the release branches on built: %s", line)
		require.Contains(t, labels[0], "br i1 %repeated_built", "the release branches on built: %s", line)
		require.True(t, strings.HasPrefix(labels[2], "repeated_release_cont"), "an unbuilt cache's release does work: %s", line)
		releases++
	}
	require.Positive(t, releases)
}

func TestSkippedLeafAllocatesNothing(t *testing.T) {
	code := `t = Tag(s)
    t = s ⊕ "!"

a, b = Pair(x, y)
    a = x
    b = y`
	// Tag runs only where s > "zz". Where it does not, its slots hold nulls for
	// cleanup, and with s borrowed there is nothing to release, so that arm
	// calls nothing, whatever the runtime names its string copy.
	script := `ws = ["z"]
s = ws[0] || "y"
x, y = "p", "q"
x, y = (Pair("a", "c") > "b") ⊕ Tag(s > "zz")
x, y`
	ir, _ := compileScriptAndCodeIR(t, "skipped_leaf", code, script)
	start := strings.Index(ir, "\nspine_leaf_else:")
	require.NotEqual(t, -1, start)
	skipped := ir[start:]
	skipped = skipped[:strings.Index(skipped, "\n\n")]
	require.NotContains(t, skipped, " call ")
}

func TestI64DivisionRunsBehindItsGuard(t *testing.T) {
	cases := []struct {
		name, script, divide string
	}{
		{"Quotient", "v = [7 0]\nx = v[0] ÷ v[1]\nx\n", "sdiv"},
		{"Remainder", "v = [7 0]\nx = v[0] % v[1]\nx\n", "srem"},
		{"InsideComparison", "v = [7 0]\nx = 9\nx = (v[0] ÷ (v[1] != 0)) > 0\nx\n", "sdiv"},
		{"ArrayCell", "x = [7 8] ÷ [0 2]\nx\n", "sdiv"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ir, _ := compileScriptAndCodeIR(t, "division_guard", "", tc.script)
			requireInstructionInBlock(t, ir, tc.divide+" i64", "div_divide")
			requireDivisionGuarded(t, ir, tc.divide)
			require.Contains(t, ir, "call void @div_zero_fail()\n  unreachable")
		})
	}
}

// requireDivisionGuarded checks that the divide's operands are the ones tested,
// in order, with the zero and MIN branches marked rare. Programs can't see a hint
// or the order, and on arm64, whose divide returns MIN for MIN ÷ -1, they see a
// MIN test that reads the divisor only where LLVM exploits the undefined divide.
func requireDivisionGuarded(t *testing.T, ir, divide string) {
	t.Helper()
	zero := regexp.MustCompile(`%div_is_zero\d* = icmp eq i64 (\S+), 0\n\s+br i1 %div_is_zero\d*, label %div_zero\d*, label %div_check_min\d*, !prof (!\d+)`).FindStringSubmatch(ir)
	require.NotNil(t, zero, "expected a rare branch on a zero divisor")
	minimum := regexp.MustCompile(`%div_is_min\d* = icmp eq i64 (\S+), -9223372036854775808\n\s+br i1 %div_is_min\d*, label %div_check_minus_one\d*, label %div_divide\d*, !prof (!\d+)`).FindStringSubmatch(ir)
	require.NotNil(t, minimum, "expected a rare branch on a MIN dividend")
	minusOne := regexp.MustCompile(`%div_is_minus_one\d* = icmp eq i64 (\S+), -1\n\s+br i1 %div_is_minus_one\d*, label %div_cont\d*, label %div_divide\d*`).FindStringSubmatch(ir)
	require.NotNil(t, minusOne, "expected the MIN path to test for a -1 divisor")
	divided := regexp.MustCompile(divide + ` i64 (\S+), (\S+)\n`).FindStringSubmatch(ir)
	require.NotNil(t, divided, "expected %s in the IR", divide)
	require.Equal(t, minimum[1], divided[1], "the MIN test must read the dividend")
	require.Equal(t, zero[1], divided[2], "the zero test must read the divisor")
	require.Equal(t, minusOne[1], divided[2], "the -1 test must read the divisor")

	for _, node := range []string{zero[2], minimum[2]} {
		weights := regexp.MustCompile(`(?m)^` + node + ` = !\{!"branch_weights", i32 (\d+), i32 (\d+)\}$`).FindStringSubmatch(ir)
		require.NotNil(t, weights, "expected branch weights at %s", node)
		rare, _ := strconv.Atoi(weights[1])
		common, _ := strconv.Atoi(weights[2])
		require.Less(t, rare, common, "the branch weights at %s must make the error path rare", node)
	}
}

// requireInstructionInBlock checks that every occurrence of instruction sits
// in a block whose label starts with blockPrefix.
func requireInstructionInBlock(t *testing.T, ir, instruction, blockPrefix string) {
	t.Helper()
	block := ""
	found := false
	for _, line := range strings.Split(ir, "\n") {
		head := strings.TrimSpace(strings.SplitN(line, ";", 2)[0])
		if label, ok := strings.CutSuffix(head, ":"); ok {
			block = label
		}
		if !strings.Contains(line, instruction) {
			continue
		}
		found = true
		require.True(t, strings.HasPrefix(block, blockPrefix), "%q runs in block %q", instruction, block)
	}
	require.True(t, found, "expected %q in the IR", instruction)
}

func TestDirectReturnSeedIndex(t *testing.T) {
	rangeFree := classifyFuncABI([]Type{I64}, []Type{I64})
	require.Equal(t, ABIReturnDirect, rangeFree.Return.Mode)
	require.Equal(t, -1, rangeFree.DirectReturnSeedParamIndex(), "a function without a range parameter takes no seed")

	ranged := classifyFuncABI([]Type{I64, Range{Iter: I64}}, []Type{I64})
	require.Equal(t, ABIReturnDirect, ranged.Return.Mode)
	require.Equal(t, 2, ranged.DirectReturnSeedParamIndex(), "a ranged function's seed follows its source parameters")

	stringReturn := classifyFuncABI([]Type{Range{Iter: I64}}, []Type{StrG{}})
	require.Equal(t, ABIReturnIndirect, stringReturn.Return.Mode)
	require.Equal(t, -1, stringReturn.DirectReturnSeedParamIndex())
}

func TestPhase1ScalarABIDirectI64(t *testing.T) {
	code := `res = Add(x, y)
    res = x + y`
	script := `res = Add(2, 3)
res`

	moduleName := "phase1_scalar_abi_i64"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	mangled := Mangle(MangleDirPath(moduleName, ""), "Add", []Type{I64, I64})

	require.Contains(t, scriptIR, "define noundef i64 @"+mangled+"(i64 noundef %0, i64 noundef %1)", "expected direct scalar signature without a hidden seed")
	require.Contains(t, scriptIR, "call i64 @"+mangled+"(i64 2, i64 3)", "expected direct scalar call without a seed")
	require.NotContains(t, scriptIR, mangled+"_ret", "single-scalar return should not use sret struct")
}

func TestDirectScalarParamsStayValuesInCallee(t *testing.T) {
	code := `res = Add(x, y)
    res = x + y`
	script := `res = Add(2, 3)
res`

	scriptIR, _ := compileScriptAndCodeIR(t, "direct_param_values", code, script)

	require.NotContains(t, scriptIR, "%x = alloca i64", "direct scalar param x should stay in SSA form by default")
	require.NotContains(t, scriptIR, "%y = alloca i64", "direct scalar param y should stay in SSA form by default")
	require.NotContains(t, scriptIR, "store i64 %0, ptr %x", "callee should not eagerly spill direct scalar param x")
	require.NotContains(t, scriptIR, "store i64 %1, ptr %y", "callee should not eagerly spill direct scalar param y")
}

func TestDirectScalarOutputsStayValuesInCallee(t *testing.T) {
	code := `sum = Add(x, y)
    sum = x + y`
	script := `res = Add(2, 3)
res`

	scriptIR, _ := compileScriptAndCodeIR(t, "direct_output_values", code, script)

	require.NotContains(t, scriptIR, "%sum = alloca i64", "direct scalar output sum should stay in SSA form by default")
	require.NotContains(t, scriptIR, "store i64 0, ptr %sum", "callee should not eagerly seed direct scalar output sum via an alloca")
}

func TestPhase1ScalarABIDirectF64(t *testing.T) {
	code := `res = AddF(x, y)
    res = x + y`
	script := `res = AddF(2.5, 3.5)
res`

	moduleName := "phase1_scalar_abi_f64"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	mangled := Mangle(MangleDirPath(moduleName, ""), "AddF", []Type{F64, F64})

	require.Contains(t, scriptIR, "define noundef double @"+mangled+"(double noundef %0, double noundef %1)", "expected direct float signature without a hidden seed")
	require.Contains(t, scriptIR, "call double @"+mangled+"(double 2.500000e+00, double 3.500000e+00)", "expected direct float call without a seed")
	require.NotContains(t, scriptIR, mangled+"_ret", "single-scalar float return should not use sret struct")
}

func TestPhase1ScalarABIMultiReturnKeepsIndirectReturn(t *testing.T) {
	code := `a, b = Pair(x, y)
    a, b = x, y`
	script := `a, b = Pair(2, 3)
a, b`

	moduleName := "phase1_scalar_abi_pair"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	mangled := Mangle(MangleDirPath(moduleName, ""), "Pair", []Type{I64, I64})

	require.Contains(t, scriptIR, "define void @"+mangled+"(", "expected indirect multi-return definition")
	require.Contains(t, scriptIR, "ptr noundef nonnull sret(%"+mangled+"_ret) \"captures\"=\"none\" %0", "expected sret pointer attrs on the indirect return slot")
	require.Contains(t, scriptIR, "i64 noundef %1, i64 noundef %2", "expected noundef attrs on direct scalar params")
	require.Contains(t, scriptIR, "call void @"+mangled+"(", "expected indirect multi-return call")
}

func TestRangeFreeIndirectReturnHasNoWriteMarkers(t *testing.T) {
	code := `res = LastRow(matrix)
    res = []0
    i = 0:2
    res = matrix[i]`
	script := `matrix = [
    1 2
    3 4
]
row = LastRow(matrix)
row`

	moduleName := "range_free_indirect_return"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	mangled := Mangle(MangleDirPath(moduleName, ""), "LastRow", []Type{
		Array{ElemType: I64, Rank: 2},
	})

	require.Contains(t, scriptIR, "define void @"+mangled+"(", "expected an indirect array return")
	require.Contains(t, scriptIR, "%"+mangled+"_ret = type { ptr }", "a range in the body is not a range parameter, so the carrier holds only the output pointer")
	require.NotContains(t, scriptIR, "_written", "a function without a range parameter has no write markers")
}

// Every body that runs writes every output (#123), so a ranged function sets
// each write marker once per executed iteration rather than at each write,
// the gated one included.
func TestRangedIndirectReturnMarksOncePerIteration(t *testing.T) {
	code := `s, n = Both(a, r)
    s = a + r
    s = r > 1 r
    n = r`
	script := `s, n = Both(0, 1:4)
s, n`

	moduleName := "ranged_markers_per_iteration"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	mangled := Mangle(MangleDirPath(moduleName, ""), "Both", []Type{I64, Range{Iter: I64}})

	start := strings.Index(scriptIR, "define void @"+mangled+"(")
	require.NotEqual(t, -1, start, "expected the ranged indirect definition")
	body := scriptIR[start:]
	body = body[:strings.Index(body, "\n}\n")]

	for _, marker := range []string{"store i1 true, ptr %s_written", "store i1 true, ptr %n_written"} {
		require.Equal(t, 1, strings.Count(body, marker), "each marker is set once per iteration: %s", marker)
		require.Greater(t, strings.Index(body, marker), strings.LastIndex(body, "ptr %n_dest"), "the markers follow the iteration's last write: %s", marker)
	}
}

// A callee without a range parameter writes every output, so its call stages
// them at zero; a ranged callee may run no iteration, which leaves the
// destination as it was, so its staging still copies the destination.
func TestCallStagingCopiesDestinationOnlyForRangedCallee(t *testing.T) {
	code := `a = Twice(x)
    a = [x x]`
	rangeFree := `p = [7 8 9]
p
p = Twice(2)
p`
	ranged := `p = [7 8 9]
p
p = Twice(0:3)
p`

	scriptIR, _ := compileScriptAndCodeIR(t, "zero_call_staging", code, rangeFree)
	require.NotContains(t, scriptIR, "@arr_i64_copy(", "a range-free call must not copy its destination into the staged slot")

	scriptIR, _ = compileScriptAndCodeIR(t, "seeded_call_staging", code, ranged)
	require.Equal(t, 1, strings.Count(scriptIR, "call ptr @arr_i64_copy("), "a ranged call stages a copy of its destination")
}

// Nested and targetless calls of a function without a range parameter pass
// only its source arguments.
func TestNestedAndTargetlessCallsPassNoSeed(t *testing.T) {
	code := `out = Square(x)
    out = x * x`
	script := `Square(Square(2))`

	moduleName := "nested_call_no_seed"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	mangled := Mangle(MangleDirPath(moduleName, ""), "Square", []Type{I64})

	require.Contains(t, scriptIR, "call i64 @"+mangled+"(i64 2)", "the nested call passes no seed")
	require.Regexp(t, `call i64 @`+mangled+`\(i64 %\w+\)`, scriptIR, "the targetless outer call passes no seed")
}

// verifyCompiledModules asserts LLVM accepts the complete code and script
// modules lowered from a source pair.
func verifyCompiledModules(t *testing.T, moduleName, codeSrc, scriptSrc string) {
	t.Helper()
	compileScriptAndCodeIR(t, moduleName, codeSrc, scriptSrc)
}

// A shared input may only alias an output of its own type. With an
// incompatible output declared first, the variant must pass over it and bind
// the input to the compatible sibling, producing valid IR for each kind.
func TestAliasVariantSkipsIncompatibleOutputs(t *testing.T) {
	const sharedSecond = "s = 1\nr, s = Mixed(s, 0:4)\nr, s"
	mangled := Mangle(MangleDirPath("alias_mismatch", ""), "Mixed", []Type{I64, Range{Iter: I64}})

	cases := []struct{ name, code, script string }{
		{"float first", "other, sum = Mixed(a, x)\n    other = x * 0.5\n    sum = a + x", sharedSecond},
		{"string first", "other, sum = Mixed(a, x)\n    other = \"n\"\n    sum = a + x", sharedSecond},
		{"array first", "other, sum = Mixed(a, x)\n    other = [x x]\n    sum = a + x", sharedSecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ir, _ := compileScriptAndCodeIR(t, "alias_mismatch", tc.code, tc.script)
			require.Contains(t, ir, "@"+mangled+"_a2_2_0(", "the input must share the second output")
		})
	}
}

func TestContextSensitiveLLVMConstructionsVerify(t *testing.T) {
	tests := []struct {
		name       string
		moduleName string
		code       string
		script     string
	}{
		{
			name:       "static strings",
			moduleName: "verify_static_strings",
			code:       `greeting = "hello"`,
			script: `local = "world"
local`,
		},
		{
			name:       "interpolation",
			moduleName: "verify_interpolation",
			script: `name = "Ada"
message = "hello -name"
message`,
		},
		{
			name:       "ranges array ranges and rank n arrays",
			moduleName: "verify_range_arrays",
			code: `out = Identity(x)
    out = x`,
			script: `rows = 0:2
matrix = [
    1 2
    3 4
]
row = Identity(matrix[rows])
row`,
		},
		{
			name:       "tables",
			moduleName: "verify_tables",
			script: `scores = [
  : Name Score
    "Ada" 10
    "Lin" 12
]
scores`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifyCompiledModules(t, tt.moduleName, tt.code, tt.script)
		})
	}
}

// LLVM's verifier does not expose context ownership for anonymous aggregate
// types, so compare their context handles directly.
func TestMappedAggregateTypesUseCompilerContext(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	c := NewCodeCompiler(ctx, "verify_type_contexts", "", ast.NewCode()).Compiler
	rangeType := Range{Iter: I64}
	tests := []struct {
		name string
		typ  Type
	}{
		{name: "range", typ: rangeType},
		{name: "array range", typ: ArrayRange{
			Array: Array{ElemType: I64, Rank: 2},
			Range: rangeType,
		}},
		{name: "rank n array", typ: Array{ElemType: I64, Rank: 2}},
		{name: "table", typ: Table{Columns: []TableColumn{
			{Name: "Score", ElemType: I64},
		}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.True(t, c.mapToLLVMType(tt.typ).Context() == ctx,
				"%s must use the compiler context", tt.name)
		})
	}
}

func TestLinkedCodeConstantsVerify(t *testing.T) {
	tests := []struct {
		name       string
		moduleName string
		code       string
		script     string
	}{
		{
			name:       "numeric",
			moduleName: "verify_numeric_constant",
			code: `pi = 3.14159

out = Double(value)
    out = value * 2.0`,
			script: `twice = Double(pi)
twice`,
		},
		{
			name:       "string",
			moduleName: "verify_string_constant",
			code: `greeting = "hello"

out = Echo(value)
    out = value`,
			script: `echoed = Echo(greeting)
echoed`,
		},
		{
			name:       "struct",
			moduleName: "verify_struct_constant",
			code: `person = Person
  : name age
    "Ada" 37

age = PersonAge(value)
    age = value.age`,
			script: `age = PersonAge(person)
age`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifyCompiledModules(t, tt.moduleName, tt.code, tt.script)
		})
	}
}

func TestLinkedCodeGlobalLookupDoesNotMutateSharedSymbol(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "verify_shared_code_symbol", "", mustParseCode(t, `alpha = 1
answer = 42`))
	require.Empty(t, cc.Compile())
	original, ok := Get(cc.Compiler.Scopes, "answer")
	require.True(t, ok)
	originalValue := original.Val
	mangledName, ok := cc.Compiler.MangledNames["answer"]
	require.True(t, ok)
	require.Equal(t, MangleConst(cc.Compiler.MangledPath, "answer"), mangledName)

	tests := []struct {
		name   string
		script string
	}{
		{name: "first", script: "first = answer + 1\nfirst"},
		{name: "second", script: "second = answer + 2\nsecond"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := NewScriptCompiler(ctx, tt.name, mustParseScript(t, tt.script), cc)
			linkCodeModuleForTest(t, ctx, sc.Compiler.Module, cc.Compiler.Module)
			require.Empty(t, sc.Compile())

			linked, source := sc.Compiler.lookupNamedSymbol("answer")
			expected := sc.Compiler.Module.NamedGlobal(mangledName)
			require.Equal(t, symbolCode, source)
			require.NotSame(t, original, linked)
			require.False(t, expected.IsNil())
			require.Equal(t, mangledName, linked.Val.Name())
			require.True(t, linked.Val == expected)
			require.True(t, linked.Val.GlobalParent() == sc.Compiler.Module)
			require.True(t, original.Val == originalValue)
			require.True(t, original.Val.GlobalParent() == cc.Compiler.Module)
			require.NoError(t, llvm.VerifyModule(sc.Compiler.Module, llvm.ReturnStatusAction))
		})
	}
}

func TestLinkedCodeStringCallDoesNotMutateSharedSymbol(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "verify_shared_code_string", "", mustParseCode(t, `fallback = "goodbye"
greeting = "hello"

out = Echo(value)
    out = value`))
	require.Empty(t, cc.Compile())
	original, ok := Get(cc.Compiler.Scopes, "greeting")
	require.True(t, ok)
	originalValue := original.Val
	originalType := original.Type
	mangledName, ok := cc.Compiler.MangledNames["greeting"]
	require.True(t, ok)
	require.Equal(t, MangleConst(cc.Compiler.MangledPath, "greeting"), mangledName)

	for _, name := range []string{"first", "second"} {
		t.Run(name, func(t *testing.T) {
			sc := NewScriptCompiler(ctx, name, mustParseScript(t, "echoed = Echo(greeting)\nechoed"), cc)
			linkCodeModuleForTest(t, ctx, sc.Compiler.Module, cc.Compiler.Module)
			require.Empty(t, sc.Compile())

			linked, source := sc.Compiler.lookupNamedSymbol("greeting")
			expected := sc.Compiler.Module.NamedGlobal(mangledName)
			require.Equal(t, symbolCode, source)
			require.False(t, expected.IsNil())
			require.True(t, linked.Val == expected)
			require.True(t, original.Val == originalValue)
			require.True(t, TypeEqual(original.Type, originalType))
			require.True(t, original.Val.GlobalParent() == cc.Compiler.Module)
			_, promotedLocally := Get(sc.Compiler.Scopes, "greeting")
			require.False(t, promotedLocally)
			require.NoError(t, llvm.VerifyModule(sc.Compiler.Module, llvm.ReturnStatusAction))
		})
	}
}

// A ranged call whose argument names one of its own destinations lowers to a
// private variant in which that input reads the output's storage once, at the
// start of each iteration. The pattern names outputs by declared position, so
// a leading output whose type cannot back the input keeps its slot in the name.
func TestAliasedInputReadsOutputInVariant(t *testing.T) {
	code := `half, res = Rev(a, x)
    half = x * 0.5
    res = a + x`
	script := `r = 10
h, r = Rev(r, 1:4)
h, r`

	ir, _ := compileScriptAndCodeIR(t, "input_alias_variant", code, script)
	mangled := Mangle(MangleDirPath("input_alias_variant", ""), "Rev", []Type{I64, Range{Iter: I64}})

	require.Contains(t, ir, "define internal void @"+mangled+"_a2_2_0(",
		"the aliased call must lower to a private variant naming the second output for the first input")
	require.Contains(t, ir, "%a_iter_input = load i64, ptr %res_dest",
		"each iteration's input reads the res output's storage as the iteration starts")
	require.NotContains(t, ir, "alias_match", "no run-time selection remains")
	require.NotContains(t, ir, "define void @"+mangled+"(", "the unaliased specialization is not emitted when only the variant is called")
}

// An unshared static-string output written into an owned-string destination
// is converted after the call, so the call uses the public specialization;
// only sharing selects a private variant.
func TestUnsharedWidenedDestinationUsesPublicSpecialization(t *testing.T) {
	code := `out, seen = Replace(current)
    out = "new"
    seen = current`
	script := `value = "hello" ⊕ "!"
other = "keep" ⊕ ""
other
other, seen = Replace(value)
other, seen`

	ir, _ := compileScriptAndCodeIR(t, "unshared_widened", code, script)
	mangled := Mangle(MangleDirPath("unshared_widened", ""), "Replace", []Type{StrH{}})

	require.Contains(t, ir, "define void @"+mangled+"(", "the unshared call uses the public specialization")
	require.NotContains(t, ir, "@"+mangled+"_a", "destination storage alone selects no private variant")
}

// A callee without a range parameter runs once per call, so a call whose
// argument names its own destination keeps the public specialization too:
// the input reads the caller's binding while the output is staged apart.
func TestSharedOrdinaryCallUsesPublicSpecialization(t *testing.T) {
	code := `out, seen = Fold(current, item)
    out = current ⊕ item
    seen = current`
	script := `value = "hello" ⊕ "!"
value, seen = Fold(value, "?")
value, seen`

	ir, _ := compileScriptAndCodeIR(t, "shared_ordinary", code, script)
	mangled := Mangle(MangleDirPath("shared_ordinary", ""), "Fold", []Type{StrH{}, StrG{}})

	require.Contains(t, ir, "define void @"+mangled+"(", "the shared call uses the public specialization")
	require.NotContains(t, ir, "@"+mangled+"_a", "sharing a binding selects no private variant without a range parameter")
}

// A read string output is solved as owned, so a nested call fed from it
// specializes on the storage the shared caller's slot actually holds.
func TestReadOutputFeedsNestedCallAtOwnedStorage(t *testing.T) {
	code := `seen = Identity(current)
    seen = current

out, kept, echo = ReadTwice(current)
    out = "first"
    saved = out
    kept = Identity(saved)
    out = "second"
    echo = current`
	script := `value = "hello" ⊕ "!"
value, kept, echo = ReadTwice(value)
value, kept, echo`

	ir, _ := compileScriptAndCodeIR(t, "read_output_owned", code, script)
	heap := Mangle(MangleDirPath("read_output_owned", ""), "Identity", []Type{StrH{}})
	static := Mangle(MangleDirPath("read_output_owned", ""), "Identity", []Type{StrG{}})

	require.Contains(t, ir, "@"+heap+"(", "the local copied from the read output is owned")
	require.NotContains(t, ir, "@"+static+"(", "no static specialization borrows the output's heap storage")
}

// Sharing widens an output only into a representation a store converts.
func TestSharableOutputWidensOnlyConvertedRepresentations(t *testing.T) {
	static := Struct{Name: "Person", Fields: []StructField{{Name: "name", Type: StrG{}}}}
	owned := Struct{Name: "Person", Fields: []StructField{{Name: "name", Type: StrH{}}}}

	require.True(t, sharableOutput(StrH{}, StrG{}), "an owned string input widens a static output")
	require.False(t, sharableOutput(StrG{}, StrH{}), "a static input cannot share an owned output")
	require.True(t, sharableOutput(static, static), "a struct shares at its exact type")
	require.False(t, sharableOutput(owned, static), "nothing converts a struct's fields, so a struct never widens one")
}

func TestRangedCallDoesNotCopyUnrelatedArrayInput(t *testing.T) {
	// Both outputs are integers, so writing them can never change the array
	// input even though it is read after the first output write. Copying it
	// per iteration would make the call quadratic.
	code := `count, value = Read(data, index)
    count = index
    t = data[index]
    value = t`
	script := `data = [0:8]
count, value = Read(data, 0:8)
count, value`

	ir, _ := compileScriptAndCodeIR(t, "unrelated_array_input", code, script)

	require.NotContains(t, ir, "@arr_i64_copy",
		"an input no output can alias must not be copied per iteration")
}

func TestRangedCallDoesNotCopyArrayInputWithMatchingOutputType(t *testing.T) {
	// The output has the same type as the input, but each iteration selects
	// only one element. Copying the input would turn this linear call quadratic.
	code := `out = Pick(data, index)
    out = [data[index]]`
	script := `data = [0:8]
result = Pick(data, 0:8)
result`

	ir, _ := compileScriptAndCodeIR(t, "matching_array_input", code, script)
	mangled := Mangle(MangleDirPath("matching_array_input", ""), "Pick", []Type{Array{ElemType: I64, Rank: 1}, Range{Iter: I64}})

	require.NotContains(t, ir, "@arr_i64_copy",
		"a matching output type must not introduce an input copy on every iteration")
	require.NotContains(t, ir, mangled+"_a",
		"an input that shares no destination calls the public specialization, not an alias variant")
}

func TestRangeCollectorScalarVariant(t *testing.T) {
	code := `res = Scale(x)
    res = x * 3`
	script := `arr = [10 20 30]
i = 0:3
scaled = [Scale(arr[i])]
scaled`

	moduleName := "collector_scalar_variant"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	mangled := Mangle(MangleDirPath(moduleName, ""), "Scale", []Type{I64})

	require.Contains(t, scriptIR, "define noundef i64 @"+mangled+"(",
		"a collector invokes the callee once per scalar yield, so promoting the argument to an internal ArrayRange must still define the scalar variant")
}

func TestArrayCellLoweringSurfacesNewError(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "array_cell_empty_vals", "", ast.NewCode())
	c := cc.Compiler

	fn := llvm.AddFunction(c.Module, "probe", llvm.FunctionType(ctx.VoidType(), nil, false))
	c.builder.SetInsertPointAtEnd(c.Context.AddBasicBlock(fn, "entry"))

	cell := &ast.CallExpression{
		Token: token.Token{Type: token.LPAREN, Literal: token.SYM_LPAREN},
		Function: &ast.Identifier{
			Token: token.Token{Type: token.IDENT, Literal: "Missing"},
			Value: "Missing",
		},
	}
	c.ExprCache[key(c.FuncNameMangled, cell)] = &ExprInfo{
		OutTypes: []Type{I64},
		ExprLen:  1,
	}
	c.Errors = append(c.Errors, &token.CompileError{Token: cell.Tok(), Msg: "prior"})
	errorsBefore := len(c.Errors)

	c.pushStmtCtx()
	defer c.popStmtCtx()
	require.NotPanics(t, func() {
		c.compileArrayLiteralCell(cell, I64, func(*Symbol) bool { return false })
	}, "a cell whose lowering records an error must leave its seed rather than index an empty result")
	require.Len(t, c.Errors, errorsBefore+1)
	require.Contains(t, c.Errors[errorsBefore].Msg, "function Missing not found")
}

func TestPhase1ScalarABIRangeVariantUsesDirectScalarBoundary(t *testing.T) {
	code := `res = Acc(a, x)
    res = a + x`
	script := `res = 10
res = Acc(res, 1:6)
res`

	moduleName := "phase1_scalar_abi_acc"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	mangled := Mangle(MangleDirPath(moduleName, ""), "Acc", []Type{I64, Range{Iter: I64}})

	require.Contains(t, scriptIR, "define internal noundef i64 @"+mangled+"_a2_1_0(", "the self-aliased range-bearing call lowers to a private variant that keeps the direct scalar return")
	require.Contains(t, scriptIR, "i64 noundef %0, ptr noundef nonnull \"captures\"=\"none\" %1, i64 noundef %2", "range-bearing variant should keep the range indirect but lower scalar input/output directly with param attrs")
	require.Contains(t, scriptIR, "call i64 @"+mangled+"_a2_1_0(", "expected direct scalar call/return for ranged accumulator case")
	require.NotContains(t, scriptIR, mangled+"_ret", "single-scalar range variant should not use sret struct")
}

func TestArrayRangeCallUsesOneStructuralDirectVariant(t *testing.T) {
	code := `out = Square(x)
    out = x * x`
	script := `i = 0:3
arr = [2 3 4]
res = Square(arr[i])
res`

	moduleName := "array_range_direct_variant"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	arrayRange := ArrayRange{
		Array: Array{ElemType: I64, Rank: 1},
		Range: Range{Iter: I64},
	}
	mangled := Mangle(MangleDirPath(moduleName, ""), "Square", []Type{arrayRange})

	require.Contains(t, scriptIR,
		"define noundef i64 @"+mangled+"(ptr noundef nonnull \"captures\"=\"none\" %0, i64 noundef %1)",
		"the ArrayRange direct variant should receive its descriptor plus the hidden output seed")
	require.Equal(t, 1, strings.Count(scriptIR, "call i64 @"+mangled+"("),
		"an immediate bare array selection should enter the callee only once")
}

func TestRankTwoArrayRangeCallUsesOneIndirectVariant(t *testing.T) {
	code := `out = Identity(x)
    out = x`
	script := `rows = 0:2
matrix = [
    1 2
    3 4
]
row = Identity(matrix[rows])
row`

	moduleName := "array_range_rank_two_indirect"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	arrayRange := ArrayRange{
		Array: Array{ElemType: I64, Rank: 2},
		Range: Range{Iter: I64},
	}
	mangled := Mangle(MangleDirPath(moduleName, ""), "Identity", []Type{arrayRange})

	require.Contains(t, scriptIR, "define void @"+mangled+"(",
		"the rank-reduced row result should use the indirect array-return ABI")
	require.Contains(t, scriptIR, "array_subarray_view",
		"the callee should read each selected rank-reduced row in place")
	require.Equal(t, 1, strings.Count(scriptIR, "call ptr @arr_i64_copy("),
		"only assigning the callee's row parameter should copy a row, into the indirect output")
	require.Contains(t, scriptIR, mangled+"_ret",
		"the indirect variant should expose output and write-flag slots")
	require.Equal(t, 1, strings.Count(scriptIR, "call void @"+mangled+"("),
		"a rank-two selection should be iterated inside one callee invocation")
}

// A loop over a matrix's cells reads each row in place, and where its range is
// known to fit it does not test the row's bounds again.
func TestMatrixCellLoopReadsRowsInPlace(t *testing.T) {
	scriptIR, _ := compileScriptAndCodeIR(t, "matrix_cell_loop", "", `matrix = [
    1 2
    3 4
]
row, col = 0:2, 0:2
sum = 0
sum = sum + matrix[row][col]
sum`)
	require.Equal(t, 2, strings.Count(scriptIR, "= alloca { i64, i64, ptr }"), "the fast and the checked loop each view the row")
	require.NotContains(t, scriptIR, "call ptr @arr_i64_copy(", "a cell read copies no row")
	rowChecks := regexp.MustCompile(`%array_subarray_dimension\d* = select`)
	require.Len(t, rowChecks.FindAllString(scriptIR, -1), 1, "only the checked loop tests the row's bounds")
}

// Legacy lowering reads a named array's string in place too, and a matrix's row
// in a loop whose range is known to fit it. A comparison that repeats a string or
// an array shares it, also one it computed, and only a target that stores it
// copies it, once in each version of a loop. An element of a temporary array is
// copied out, since that array is freed right after the read.
func TestLegacyReadsBorrowFromNamedArrays(t *testing.T) {
	code := `n = Same(s, t)
    n = 0
    n = s == t 1

n = First(row)
    n = 0
    n = row[0]

p, q = Pair(a, b)
    p = a
    q = b`
	copies := regexp.MustCompile(`@(strdup|arr_i64_copy)\(ptr %(array_element|arr_get_checked|array_subarray_view|str_concat_result|arr_new)\d*\)`)
	for _, tc := range []struct {
		name      string
		statement string
		copies    int
	}{
		{"CallArgument", `n = Same(words[1], "b")`, 0},
		{"Print", `words[1]`, 0},
		{"RangedComparison", `n = words[i] == "b" i`, 0},
		{"RangedOperand", `x = words[i] ⊕ "!"`, 0},
		{"RepeatedOperand", `n = Same(words[1] > Pair("a", "aa"))`, 0},
		{"RepeatedTemporary", `n = Same((words[1] ⊕ "!") > Pair("a", "aa"))`, 0},
		{"RepeatedArray", `[1 2] > Pair(1, 2)`, 0},
		{"RangedTargets", `x, _ = (words[i] ⊕ "!") > Pair("a", "aa")`, 2},
		{"TemporaryArray", `x = (words ⊕ ["d"])[i] ⊕ "!"`, 1},
		{"RowInCheckedLoopOnly", `n = n + First(matrix[i])`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scriptIR, _ := compileScriptAndCodeIR(t, "legacyRead"+tc.name, code, `words = ["a" "b"]
matrix = [
    1 2
    3 4
]
i = 0:2
x = "old"
n = 0
words, x, n, i
matrix
`+tc.statement+`
x, n`)
			require.Len(t, copies.FindAllString(scriptIR, -1), tc.copies)
			require.NotContains(t, scriptIR, "@strcmp(ptr %str_copy", "a comparison copies only what a target stores")
		})
	}
}

// Shared drivers must advance in lockstep. Until callee specializations encode
// driver identity, keep the shared loop at the caller and invoke a scalar call.
func TestSharedDriverUsesScalarCall(t *testing.T) {
	code := `out = Add(x, y)
    out = x + y`
	script := `i = 0:3
arr = [10 20 30]
res = Add(arr[i], i)
res`

	moduleName := "array_range_shared_driver"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	scalarMangled := Mangle(MangleDirPath(moduleName, ""), "Add", []Type{I64, I64})
	arrayRangeMangled := Mangle(MangleDirPath(moduleName, ""), "Add", []Type{
		ArrayRange{
			Array: Array{ElemType: I64, Rank: 1},
			Range: Range{Iter: I64},
		},
		Range{Iter: I64},
	})

	require.Contains(t, scriptIR, "define noundef i64 @"+scalarMangled+"(i64 noundef %0, i64 noundef %1)",
		"a shared driver must select the ordinary scalar specialization")
	require.GreaterOrEqual(t, strings.Count(scriptIR, "call i64 @"+scalarMangled+"("), 1,
		"the shared caller-side loop should invoke the scalar specialization")
	require.Contains(t, scriptIR, "call i64 @"+scalarMangled+"(i64 %array_element, i64 %iter)",
		"the array access and scalar argument should use the same caller-loop iterator")
	require.NotContains(t, scriptIR, arrayRangeMangled,
		"arr[i] and i must not become independent callee iterators")
}

func TestRangeIndirectCallUsesOneCalleeVariant(t *testing.T) {
	code := `left, right = Pair(x)
    left = x
    right = x + 1`
	script := `left, right = Pair(0:3)
left, right`

	moduleName := "range_indirect_one_call"
	scriptIR, _ := compileScriptAndCodeIR(t, moduleName, code, script)
	mangled := Mangle(MangleDirPath(moduleName, ""), "Pair", []Type{Range{Iter: I64}})

	require.Contains(t, scriptIR, "define void @"+mangled+"(",
		"a multi-output Range specialization should keep the indirect-return ABI")
	require.Contains(t, scriptIR, mangled+"_ret",
		"the indirect Range variant should expose output and write-flag slots")
	require.Equal(t, 1, strings.Count(scriptIR, "call void @"+mangled+"("),
		"a bare Range should be iterated by one callee invocation")
}

func TestConditionalDirectCallArgsDoNotPromoteDirectParams(t *testing.T) {
	code := `res = Id(x)
    res = x

res = CondId(x, y)
    res = x
    res = y > 0 Id(x)`
	script := `res = CondId(2, 1)
res`

	scriptIR, _ := compileScriptAndCodeIR(t, "conditional_direct_call_args", code, script)

	require.NotContains(t, scriptIR, "%x = alloca i64", "direct call args in conditional lowering should not force param spills")
	require.NotContains(t, scriptIR, "%y = alloca i64", "condition-only direct params should not be promoted")
	require.NotContains(t, scriptIR, "store i64 %0, ptr %x", "conditional direct call should keep x in value form")
	require.NotContains(t, scriptIR, "store i64 %1, ptr %y", "conditional direct call should keep y in value form")
}

func TestRangeBearingDirectOutputsStayValuesAcrossIterations(t *testing.T) {
	code := `sum = Acc(a, x)
    sum = a + x`
	script := `res = 10
res = Acc(res, 1:4)
res`

	scriptIR, _ := compileScriptAndCodeIR(t, "loop_direct_output_values", code, script)

	require.NotContains(t, scriptIR, "%sum = alloca i64", "loop-carried direct scalar outputs should stay in SSA form by default")
	require.Contains(t, scriptIR, "phi i64", "loop-carried direct scalar outputs should converge through PHI state")
}

func TestDescendingRangeDirectOutputsStayValuesAcrossIterations(t *testing.T) {
	code := `sum = Acc(a, x)
    sum = a + x`
	script := `res = 10
res = Acc(res, 5:0:-1)
res`

	scriptIR, _ := compileScriptAndCodeIR(t, "loop_direct_output_values_desc", code, script)

	require.NotContains(t, scriptIR, "%sum = alloca i64", "descending loop-carried direct scalar outputs should stay in SSA form by default")
	require.Contains(t, scriptIR, "phi i64", "descending loop-carried direct scalar outputs should converge through PHI state")
	require.Contains(t, scriptIR, "%loop_more_desc = icmp sgt i64 %iter, %loop_last_bound", "a descending range continues while an element above its stop follows")
}

// A constant step of 1 or -1 tests each element against stop before running
// it, the shape LLVM narrows best; any other step tests whether another
// element follows before stepping, against stop - step saturated.
func TestRangeLoopShapeFollowsStep(t *testing.T) {
	unit, _ := compileScriptAndCodeIR(t, "unit_step_loop", "", "s = 0\ni = 0:10\ns = s + i\ns")
	require.Contains(t, unit, "%loop_in_range = icmp slt i64 %iter, 10", "a unit step tests each element against stop")
	require.NotContains(t, unit, "llvm.ssub.sat.i64", "a unit step needs no saturated last bound")

	stepped, _ := compileScriptAndCodeIR(t, "tested_step_loop", "", "s = 0\ni = 0:10:3\ns = s + i\ns")
	require.Contains(t, stepped, "%loop_last_bound = call i64 @llvm.ssub.sat.i64(i64 10, i64 3)", "another step tests against stop - step, saturated")
	require.Contains(t, stepped, "%iter_next = add nsw i64 %iter, 3", "the tested increment always yields an element")
}

func TestInferCallParamTypesUsesScalarizedVariantWhenRangesConsumed(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	c := NewCompiler(ctx, "call_param_type_select", nil)
	info := &ExprInfo{
		Ranges:               []*RangeInfo{{Name: "i"}},
		CallParamTypes:       []Type{I64, Range{Iter: I64}},
		ScalarCallParamTypes: []Type{I64, I64},
	}
	Put(c.Scopes, "i", &Symbol{Type: I64})

	paramTypes := c.inferCallParamTypes(info)

	require.Len(t, paramTypes, 2)
	require.True(t, TypeEqual(paramTypes[0], I64))
	require.True(t, TypeEqual(paramTypes[1], I64))
}

func TestInferCallParamTypesUsesOriginalVariantWhenRangesPending(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	c := NewCompiler(ctx, "call_param_type_select", nil)
	info := &ExprInfo{
		Ranges:               []*RangeInfo{{Name: "i"}},
		CallParamTypes:       []Type{I64, Range{Iter: I64}},
		ScalarCallParamTypes: []Type{I64, I64},
	}
	Put(c.Scopes, "i", &Symbol{Type: Range{Iter: I64}})

	paramTypes := c.inferCallParamTypes(info)

	require.Len(t, paramTypes, 2)
	require.True(t, TypeEqual(paramTypes[0], I64))
	require.True(t, TypeEqual(paramTypes[1], Range{Iter: I64}))
}

func TestStringCompileDecodesEscapes(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "string_escape", "", `"line\n\x21"`)
	require.Contains(t, ir, `@printf_fmt_0 = constant [8 x i8] c"line\0A!\0A\00"`)
}

func TestStringCompileDistinguishesByteAndUnicodeEscapes(t *testing.T) {
	ir, _ := compileScriptAndCodeIR(t, "string_escape_encoding", "", `"\xff\u00ff\u03c0\U0001f680"`)
	require.Contains(t, ir, `@printf_fmt_0 = constant [11 x i8] c"\FF\C3\BF\CF\80\F0\9F\9A\80\0A\00"`)
}

func TestFormatIdentifiers(t *testing.T) {
	input := `x = 5
six = 6
x, six`

	l := lexer.New("TestFormatIdentifiers", input)
	sp := parser.NewScriptParser(l)
	program := sp.Parse()

	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "testFormatIdentifiers", "", ast.NewCode())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	sc.Compile()
	testStr := "x = -x, six = -six"
	sl := &ast.StringLiteral{
		Token: token.Token{
			FileName: "FormatIdentifiers",
			Type:     token.STRING,
			Literal:  testStr,
			Line:     1,
			Column:   1,
		},
	}
	res, vals, _ := sc.Compiler.formatString(sl.Token, sl.Token.Literal)
	expStr := "x = %lld, six = %lld"
	if res != expStr {
		t.Errorf("formattedStr does not match expected. got: %s, expected: %s", res, expStr)
	}
	if len(vals) != 2 {
		t.Errorf("len(vals) does not match expected. got: %d, expected: 2", len(vals))
	}
	expVals := []llvm.Value{llvm.ConstInt(sc.Compiler.Context.Int64Type(), 5, false), llvm.ConstInt(sc.Compiler.Context.Int64Type(), 6, false)}
	for i, val := range vals {
		if val != expVals[i] {
			t.Errorf("vals[%d] does not match expected.", i)
			t.Error("got", val, "expected", expVals[i])
		}
	}
}

func TestConstCompile(t *testing.T) {
	input := `pi = 3.1415926535
answer = 42
greeting = "hello\n\x41"`

	l := lexer.New("TestConstCompile", input)
	cp := parser.NewCodeParser(l)
	code := cp.Parse()

	c := NewCodeCompiler(llvm.NewContext(), "testConst", "", code)
	c.Compile()
	ir := c.Compiler.GenerateIR()
	require.Equal(t, "Pt_9testConst_p_2pi", c.Compiler.MangledNames["pi"])
	require.Equal(t, "Pt_9testConst_p_6answer", c.Compiler.MangledNames["answer"])
	require.Equal(t, "Pt_9testConst_p_8greeting", c.Compiler.MangledNames["greeting"])

	// Constants are now mangled per C ABI spec: Pt_[ModPath]_p_[Name]
	expPi := "@Pt_9testConst_p_2pi = unnamed_addr constant double f0x400921FB54411744"
	if !strings.Contains(ir, expPi) {
		t.Errorf("IR does not contain global constant for pi. Exp: %s, ir: \n%s", expPi, ir)
	}

	expAns := "@Pt_9testConst_p_6answer = unnamed_addr constant i64 42"
	if !strings.Contains(ir, expAns) {
		t.Errorf("IR does not contain global constant for answer. Exp: %s, ir: \n%s", expAns, ir)
	}

	expGreeting := `@Pt_9testConst_p_8greeting = unnamed_addr constant [8 x i8] c"hello\0AA\00"`

	if !strings.Contains(ir, expGreeting) {
		t.Errorf("IR does not contain global constant for greeting. Exp: %s, ir: \n%s", expGreeting, ir)
	}
}

func TestStructStringConstantDecodesEscapes(t *testing.T) {
	code := mustParseCode(t, `p = Person
  : name
    "\x41da\n"`)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "structStringEscape", "", code)
	errs := cc.Compile()
	require.Empty(t, errs)
	require.Contains(t, cc.Compiler.GenerateIR(), `c"Ada\0A\00"`)
}

func TestCompilerModuleTargetMetadata(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "target_metadata", "", ast.NewCode())

	triple, dataLayout := defaultModuleTargetMetadata()
	require.NotEmpty(t, triple, "expected default target triple to be available")
	require.Equal(t, triple, cc.Compiler.Module.Target())
	require.NotEmpty(t, cc.Compiler.Module.DataLayout())
	if dataLayout != "" {
		require.Equal(t, dataLayout, cc.Compiler.Module.DataLayout())
	}

	ir := cc.Compiler.GenerateIR()
	require.Contains(t, ir, `target triple = "`)
	require.Contains(t, ir, `target datalayout = "`)
}

func TestStructRepeatedDefs(t *testing.T) {
	codeA := mustParseCode(t, `p = Person
  : name age
    "Tejas" 35`)
	codeB := mustParseCode(t, `q = Person
  : name age
    "Ada" 28`)

	merged := ast.NewCode()
	merged.Append(codeA)
	merged.Append(codeB)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "repeatedStructDefs", "", merged)
	errs := cc.Compile()
	require.Empty(t, errs, "expected same-order repeated struct defs to compile")
}

func TestStructAmbiguousFieldOrder(t *testing.T) {
	codeA := mustParseCode(t, `p = Person
  : name age
    "Tejas" 35`)
	codeB := mustParseCode(t, `q = Person
  : age name
    28 "Ada"`)

	merged := ast.NewCode()
	merged.Append(codeA)
	merged.Append(codeB)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "ambiguousFieldOrder", "", merged)
	errs := cc.Compile()
	require.NotEmpty(t, errs, "expected field order error")

	found := false
	for _, err := range errs {
		if strings.Contains(err.Error(), "fields reordered") {
			found = true
			break
		}
	}
	require.True(t, found, "expected field order error, got: %v", errs)
}

func TestStructUnknownField(t *testing.T) {
	codeA := mustParseCode(t, `p = Person
  : name age score
    "Tejas" 35 100`)
	codeB := mustParseCode(t, `q = Person
  : name height
    "Ada" 170`)

	merged := ast.NewCode()
	merged.Append(codeA)
	merged.Append(codeB)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "unknownField", "", merged)
	errs := cc.Compile()
	require.NotEmpty(t, errs, "expected unknown field error")

	found := false
	for _, err := range errs {
		if strings.Contains(err.Error(), `field "height" not in struct type Person`) {
			found = true
			break
		}
	}
	require.True(t, found, "expected unknown field error, got: %v", errs)
}

func TestStructFieldTypeMismatch(t *testing.T) {
	codeA := mustParseCode(t, `p = Person
  : name age height
    "Tejas" 35 184.5`)
	codeB := mustParseCode(t, `q = Person
  : name age
    "Ada" 28.5`)

	merged := ast.NewCode()
	merged.Append(codeA)
	merged.Append(codeB)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "typeMismatch", "", merged)
	errs := cc.Compile()
	require.NotEmpty(t, errs, "expected type mismatch error")

	found := false
	for _, err := range errs {
		if strings.Contains(err.Error(), "expects I64") {
			found = true
			break
		}
	}
	require.True(t, found, "expected type mismatch error, got: %v", errs)
}

func TestStructSameArityConflictingTypes(t *testing.T) {
	codeA := mustParseCode(t, `p = Person
  : name age
    "Tejas" 35`)
	codeB := mustParseCode(t, `q = Person
  : name age
    35 "Ada"`)

	merged := ast.NewCode()
	merged.Append(codeA)
	merged.Append(codeB)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "sameArityConflict", "", merged)
	errs := cc.Compile()
	require.NotEmpty(t, errs, "expected type conflict error for same-arity definitions")

	found := false
	for _, err := range errs {
		if strings.Contains(err.Error(), `struct field "name" expects`) {
			found = true
			break
		}
	}
	require.True(t, found, "expected field type conflict error, got: %v", errs)
}

func TestStructSubsetDefs(t *testing.T) {
	codeA := mustParseCode(t, `p = Person
  : name age height
    "Tejas" 35 184.5`)
	codeB := mustParseCode(t, `q = Person
  : age name
    28 "Ada"`)

	merged := ast.NewCode()
	merged.Append(codeA)
	merged.Append(codeB)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "subsetStructDefs", "", merged)
	errs := cc.Compile()
	require.Empty(t, errs, "expected subset/reordered struct definition to compile")
}

func TestStructMaxHeaderDef(t *testing.T) {
	// Smaller statement first, larger definition second — larger wins.
	codeA := mustParseCode(t, `q = Person
  : age name
    28 "Ada"`)
	codeB := mustParseCode(t, `p = Person
  : name age height
    "Tejas" 35 184.5`)

	merged := ast.NewCode()
	merged.Append(codeA)
	merged.Append(codeB)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "maxHeaderDef", "", merged)
	errs := cc.Compile()
	require.Empty(t, errs, "expected max-header definition to compile")

	schema, ok := cc.Compiler.StructCache["Person"]
	require.True(t, ok, "expected Person in StructCache")
	require.Len(t, schema.Fields, 3, "expected 3 fields from max-header definition")
}

func TestStructEmptyInit(t *testing.T) {
	code := mustParseCode(t, `p = Person
  : name age
    "Tejas" 35
q = Person`)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "emptyStructInit", "", code)
	errs := cc.Compile()
	require.Empty(t, errs, "expected empty struct initializer to compile after definition")
}

func TestStructUseBeforeDef(t *testing.T) {
	// Build the AST directly to test the compiler guard independently.
	code := ast.NewCode()
	code.Statements = append(code.Statements, &ast.StructStatement{
		Token: token.Token{Type: token.ASSIGN, Literal: "="},
		Name:  &ast.Identifier{Token: token.Token{Type: token.IDENT, Literal: "q"}, Value: "q"},
		Value: &ast.StructLiteral{
			Token: token.Token{Type: token.IDENT, Literal: "Person"},
		},
	})

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "structUseBeforeDef", "", code)
	errs := cc.Compile()
	require.NotEmpty(t, errs, "expected undefined struct type error")

	found := false
	for _, err := range errs {
		if strings.Contains(err.Error(), "struct type Person has not been defined") {
			found = true
			break
		}
	}
	require.True(t, found, "expected undefined struct type error, got: %v", errs)
}

func TestCompilerIdentifierCannotBeSourceIdentifier(t *testing.T) {
	tsCounter, cCounter := 0, 0
	tsName := freshCompilerIdentifier(tsPrefix, "loop", &tsCounter).Value
	cName := freshCompilerIdentifier(cPrefix, "loop", &cCounter).Value
	require.NotEqual(t, tsName, cName)

	l := lexer.New("internal.pt", tsName)
	tok, err := l.NextToken()

	require.Nil(t, err)
	require.NotEqual(t, token.IDENT, tok.Type)
}

func TestOutputTempNamesRetainDestinations(t *testing.T) {
	code := `left, right = Pair(x)
    left = x
    right = x + 1`
	script := `result = 10
result = 1:3 < 3 result + 1
left, right = Pair(1:2)
result, left, right`

	ir, _ := compileScriptAndCodeIR(t, "output_temp_names", code, script)

	require.Contains(t, ir, "$c_cond_result_")
	require.Contains(t, ir, "$c_cond_stage_result_")
	require.Contains(t, ir, "$c_output_left_")
	require.Contains(t, ir, "$c_output_right_")
}

func TestStructUnknownFieldNoSpuriousError(t *testing.T) {
	codeA := mustParseCode(t, `p = Person
  : name age
    "Tejas" 35`)
	codeB := mustParseCode(t, `q = Person
  : height age
    170 28`)

	merged := ast.NewCode()
	merged.Append(codeA)
	merged.Append(codeB)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "unknownFieldNoSpurious", "", merged)
	errs := cc.Compile()
	require.NotEmpty(t, errs, "expected redefined struct error")

	found := false
	for _, err := range errs {
		if strings.Contains(err.Error(), "struct Person redefined with different fields") {
			found = true
		}
		require.NotContains(t, err.Error(), "fields reordered",
			"should not emit spurious order error for redefined struct")
	}
	require.True(t, found, "expected redefined struct error, got: %v", errs)
}

func TestMakeSeededTempOutputsCopiesPointerSeed(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "ptr_seed_module", "", ast.NewCode())
	c := NewCompiler(ctx, cc.Compiler.MangledPath, cc)
	c.FuncNameMangled = "ptr_seed_fn"
	c.FuncCache[c.FuncNameMangled] = &FuncInfo{Vars: make(map[string]Type)}

	// Simulate the entry block state used by compileFuncBlock.
	fnType := llvm.FunctionType(ctx.VoidType(), nil, false)
	fn := llvm.AddFunction(c.Module, "ptr_seed_fn", fnType)
	entry := ctx.AddBasicBlock(fn, "entry")
	c.builder.SetInsertPointAtEnd(entry)

	// Function scope with an existing pointer-typed value named "seed"
	PushScope(&c.Scopes, FuncScope)
	ptrType := Ptr{Elem: Int{Width: 64}}
	global := llvm.AddGlobal(c.Module, ctx.Int64Type(), "seed_global")
	global.SetInitializer(llvm.ConstInt(ctx.Int64Type(), 5, false))
	Put(c.Scopes, "seed", &Symbol{
		Val:      global,
		Type:     ptrType,
		FuncArg:  true,
		Borrowed: true,
		ReadOnly: true,
	})

	// Act: seed an independent temporary from a pointer-backed destination.
	dest := []*ast.Identifier{{Value: "seed"}}
	outTypes := []Type{I64}
	outputs := c.makeSeededTempOutputs(dest, outTypes)

	require.Len(t, outputs, 1, "expect a single output symbol")
	require.NotEqual(t, global.String(), outputs[0].Val.String(), "expected an independent output slot")
	require.Equal(t, ptrType, outputs[0].Type, "expected pointer type to be preserved")

	c.builder.CreateRetVoid()

	ir := c.Module.String()
	require.Contains(t, ir, "load i64, ptr @seed_global", "expected destination seed to be loaded")
	require.Contains(t, ir, "store i64", "expected destination seed to initialize the independent slot")
}

func TestCompileCondScalarStrHUsesBranch(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "cond_scalar_strh", "", ast.NewCode())
	c := NewCompiler(ctx, cc.Compiler.MangledPath, cc)

	fnType := llvm.FunctionType(ctx.VoidType(), nil, false)
	fn := llvm.AddFunction(c.Module, "cond_scalar_strh_fn", fnType)
	entry := ctx.AddBasicBlock(fn, "entry")
	c.builder.SetInsertPointAtEnd(entry)

	lhsGlobal := c.createGlobalString("lhs_str", "banana", llvm.PrivateLinkage)
	rhsGlobal := c.createGlobalString("rhs_str", "apple", llvm.PrivateLinkage)
	lhs := &Symbol{Type: StrH{}, Val: c.copyString(lhsGlobal)}
	rhs := &Symbol{Type: StrH{}, Val: c.copyString(rhsGlobal)}

	res := c.compileCondScalar(token.SYM_GTR, lhs, rhs)
	require.Equal(t, StrH{}, res.Type)

	c.free([]llvm.Value{res.Val})
	c.builder.CreateRetVoid()

	ir := c.Module.String()
	require.Contains(t, ir, "cond_lhs_true", "StrH CondScalar should lower with explicit branching")
	require.Contains(t, ir, "cond_lhs_false", "StrH CondScalar should lower with explicit branching")
	require.NotContains(t, ir, "select i1", "StrH CondScalar should not use select")
}

func TestCanUseCondSelectWhitelist(t *testing.T) {
	require.True(t, canUseCondSelect(Int{Width: 64}))
	require.True(t, canUseCondSelect(Float{Width: 64}))
	require.True(t, canUseCondSelect(StrG{}))

	require.False(t, canUseCondSelect(StrH{}))
	require.False(t, canUseCondSelect(Array{ElemType: I64, Rank: 1}))
}

func TestArrayOperatorRejectsDifferentRanks(t *testing.T) {
	script := `row = [1 2]
matrix = [row]
result = row + matrix
result`

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "array_rank_mismatch", "", ast.NewCode())
	program := mustParseScript(t, script)
	sc := NewScriptCompiler(ctx, t.Name(), program, cc)

	errs := sc.Compile()
	require.NotEmpty(t, errs, "expected different array ranks to fail")

	messages := make([]string, len(errs))
	for i, err := range errs {
		messages[i] = err.Error()
	}
	require.Contains(t, strings.Join(messages, "\n"), "operator \"+\" requires arrays with the same rank, got 1 and 2")
}

func TestAffineArrayIndexExprUsesVersionedLoop(t *testing.T) {
	script := `arr = [10 20 30 40 50]
i = 0:4
x = arr[i + 1] + 1
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "affine_expr_emit", "", script)
	require.Contains(t, scriptIR, "idx_affine_all_safe", "expected affine safety predicate in script IR")
	require.Contains(t, scriptIR, "loop_affine_fast", "expected affine fast loop block in script IR")
	require.Contains(t, scriptIR, "loop_affine_checked", "expected affine checked loop block in script IR")
	require.NotContains(t, scriptIR, "arr_get_affine_fast", "versioned loop fast path should not branch per iteration")
}

func TestAffineArrayIndexExprNegativeStepUsesVersionedLoop(t *testing.T) {
	script := `arr = [10 20 30 40 50]
j = 4:0:-1
x = arr[j - 1] + 1
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "affine_expr_emit_neg", "", script)
	require.Contains(t, scriptIR, "idx_affine_all_safe", "expected affine safety predicate in script IR")
	require.Contains(t, scriptIR, "loop_affine_fast", "expected affine fast loop block in script IR")
	require.Contains(t, scriptIR, "loop_affine_checked", "expected affine checked loop block in script IR")
	require.NotContains(t, scriptIR, "arr_get_affine_fast", "versioned loop fast path should not branch per iteration")
}

func TestAffineCollectorUsesVersionedLoop(t *testing.T) {
	script := `arr = [10 20 30 40 50]
i = 0:4
x = [arr[i + 1]]
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "affine_collector_emit", "", script)
	require.Contains(t, scriptIR, "idx_affine_all_safe", "expected affine safety predicate in collector IR")
	require.Contains(t, scriptIR, "loop_affine_fast", "expected affine fast loop block for collector IR")
	require.Contains(t, scriptIR, "loop_affine_checked", "expected affine checked loop block for collector IR")
}

func TestAffineConditionalCollectorUsesVersionedLoop(t *testing.T) {
	script := `arr = [10 20 30 40 50]
i = 0:4
x = arr[i + 1] > 0 [arr[i + 1]]
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "affine_cond_collector_emit", "", script)
	require.Contains(t, scriptIR, "idx_affine_all_safe", "expected affine safety predicate in conditional collector IR")
	require.Contains(t, scriptIR, "loop_affine_fast", "expected affine fast loop block for conditional collector IR")
	require.Contains(t, scriptIR, "loop_affine_checked", "expected affine checked loop block for conditional collector IR")
}

func TestAffinePendingCollectorUsesVersionedLoop(t *testing.T) {
	script := `arr = [10 20 30 40 50]
i = 0:2
j = 0:4
x = i < 2 [arr[j + 1]]
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "affine_pending_collector_emit", "", script)
	require.Contains(t, scriptIR, "idx_affine_all_safe", "expected affine safety predicate in pending collector IR")
	require.Contains(t, scriptIR, "loop_affine_fast", "expected affine fast loop block for pending collector IR")
	require.Contains(t, scriptIR, "loop_affine_checked", "expected affine checked loop block for pending collector IR")
}

func TestAffineStagedConditionalLocalRangeUsesVersionedLoop(t *testing.T) {
	script := `arr = [10 20 30 40 50]
i = 0:2
j = 0:4
x = i < 2 arr[j + 1] + 1
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "affine_cond_stage_local_emit", "", script)
	require.Contains(t, scriptIR, "idx_affine_all_safe", "expected affine safety predicate in staged conditional local range IR")
	require.Contains(t, scriptIR, "loop_affine_fast", "expected affine fast loop block for staged conditional local range IR")
	require.Contains(t, scriptIR, "loop_affine_checked", "expected affine checked loop block for staged conditional local range IR")
}

// A field read's loop versions on its rewritten receiver, whose index reads
// the range literal's iterator.
func TestAffineDotReceiverUsesVersionedLoop(t *testing.T) {
	code := `p = Person
  : age
    28

out = Pick(n)
    _ = n
    out = p
`
	script := `arr = [10 20 30 40 50]
x = Pick(arr[0:4]).age
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "affine_dot_emit", code, script)
	require.Contains(t, scriptIR, "idx_affine_all_safe", "expected affine safety predicate in dot receiver IR")
	require.Contains(t, scriptIR, "loop_affine_fast", "expected affine fast loop block for dot receiver IR")
	require.Contains(t, scriptIR, "loop_affine_checked", "expected affine checked loop block for dot receiver IR")
}

func TestAffineArrayIndexStmtInFuncUsesCheckedPath(t *testing.T) {
	code := `out = pick(arr, i)
    t = arr[i + 1]
    out = t
`
	script := `arr = [10 20 30 40 50]
i = 0:4
out = pick(arr, i)
out`

	scriptIR, codeIR := compileScriptAndCodeIR(t, "affine_stmt_emit", code, script)
	combinedIR := scriptIR + "\n" + codeIR
	require.NotContains(t, combinedIR, "arr_get_affine_fast", "function-body indexing should use normal checked path")
	require.Contains(t, combinedIR, "idx_in_bounds", "function-body indexing should emit checked bounds predicate")
	require.Contains(t, combinedIR, "arr_get_oob", "function-body indexing should emit checked OOB block")
}

func TestNonAffineArrayIndexExprUsesCheckedPath(t *testing.T) {
	script := `arr = [10 20 30 40 50]
i = 0:2
x = arr[i * i - 2i + 3] + 1
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "non_affine_expr_emit", "", script)
	require.NotContains(t, scriptIR, "idx_affine_all_safe", "non-affine index must not emit affine predicate")
	require.NotContains(t, scriptIR, "arr_get_affine_fast", "non-affine index must not emit affine fast block")
	require.Contains(t, scriptIR, "idx_in_bounds", "non-affine index should use checked bounds predicate")
	require.Contains(t, scriptIR, "arr_get_oob", "non-affine index should use checked OOB block")
}

func TestNonAffineCollectorUsesCheckedPath(t *testing.T) {
	script := `arr = [10 20 30 40 50]
i = 0:5
x = [arr[i % 3]]
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "non_affine_collector_emit", "", script)
	require.NotContains(t, scriptIR, "idx_affine_all_safe", "non-affine collector index must not emit affine predicate")
	require.NotContains(t, scriptIR, "loop_affine_fast", "non-affine collector index must not emit affine fast loop")
	require.Contains(t, scriptIR, "idx_in_bounds", "non-affine collector index should use checked bounds predicate")
	require.Contains(t, scriptIR, "arr_get_oob", "non-affine collector index should use checked OOB block")
}

func TestNonAffineArrayIndexStmtInFuncUsesCheckedPath(t *testing.T) {
	code := `out = pick_poly(arr, i)
    t = arr[i * i - 2i + 3]
    out = t
`
	script := `arr = [10 20 30 40 50]
i = 0:2
out = pick_poly(arr, i)
out`

	scriptIR, codeIR := compileScriptAndCodeIR(t, "non_affine_stmt_emit", code, script)
	combinedIR := scriptIR + "\n" + codeIR
	require.NotContains(t, combinedIR, "idx_affine_all_safe", "non-affine index must not emit affine predicate")
	require.NotContains(t, combinedIR, "arr_get_affine_fast", "non-affine index must not emit affine fast block")
	require.Contains(t, combinedIR, "idx_in_bounds", "non-affine index should use checked bounds predicate")
	require.Contains(t, combinedIR, "arr_get_oob", "non-affine index should use checked OOB block")
}

func TestNonAffineModuloArrayIndexExprUsesCheckedPath(t *testing.T) {
	script := `arr = [10 20 30 40 50]
i = 0:5
x = arr[i % 3] + 1
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "non_affine_mod_expr_emit", "", script)
	require.NotContains(t, scriptIR, "idx_affine_all_safe", "modulo index must not emit affine predicate")
	require.NotContains(t, scriptIR, "loop_affine_fast", "modulo index must not emit affine fast loop")
	require.Contains(t, scriptIR, "idx_in_bounds", "modulo index should use checked bounds predicate")
	require.Contains(t, scriptIR, "arr_get_oob", "modulo index should use checked OOB block")
}

func TestNonAffineQuotientArrayIndexExprUsesCheckedPath(t *testing.T) {
	script := `arr = [10 20 30 40 50]
i = 0:6
x = arr[i ÷ 2 + 1] + 1
x`

	scriptIR, _ := compileScriptAndCodeIR(t, "non_affine_quo_expr_emit", "", script)
	require.NotContains(t, scriptIR, "idx_affine_all_safe", "quotient index must not emit affine predicate")
	require.NotContains(t, scriptIR, "loop_affine_fast", "quotient index must not emit affine fast loop")
	require.Contains(t, scriptIR, "idx_in_bounds", "quotient index should use checked bounds predicate")
	require.Contains(t, scriptIR, "arr_get_oob", "quotient index should use checked OOB block")
}

func TestCallStatusCheckedEmitsTrap(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "status_checked_trap", "", ast.NewCode())
	c := NewCompiler(ctx, cc.Compiler.MangledPath, cc)

	fnType := llvm.FunctionType(ctx.VoidType(), nil, false)
	fn := llvm.AddFunction(c.Module, "status_checked_fn", fnType)
	entry := ctx.AddBasicBlock(fn, "entry")
	c.builder.SetInsertPointAtEnd(entry)

	failTy := llvm.FunctionType(ctx.Int32Type(), nil, false)
	failFn := llvm.AddFunction(c.Module, "always_fail_status", failTy)
	c.callStatusChecked(failTy, failFn, nil, "status_checked")
	c.builder.CreateRetVoid()

	ir := c.Module.String()
	require.Contains(t, ir, "call i32 @always_fail_status()", "expected status-returning call")
	require.Contains(t, ir, "status_checked_fail", "expected fail block for non-zero status")
	require.Contains(t, ir, "call void @llvm.trap()", "expected trap on runtime failure")
	require.Contains(t, ir, "unreachable", "expected fail block terminator")
}

func TestPushValOwnNullStrHEmitsTrapPath(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "status_checked_push_null", "", ast.NewCode())
	c := NewCompiler(ctx, cc.Compiler.MangledPath, cc)

	fnType := llvm.FunctionType(ctx.VoidType(), nil, false)
	fn := llvm.AddFunction(c.Module, "status_checked_push_fn", fnType)
	entry := ctx.AddBasicBlock(fn, "entry")
	c.builder.SetInsertPointAtEnd(entry)

	acc := c.NewArrayAccumulator(Array{ElemType: StrH{}, Rank: 1})
	nullStr := llvm.ConstPointerNull(llvm.PointerType(c.Context.Int8Type(), 0))
	c.PushValOwn(acc, &Symbol{Val: nullStr, Type: StrH{}})
	c.builder.CreateRetVoid()

	ir := c.Module.String()
	require.Contains(t, ir, "call i32 @arr_str_push_own", "expected owned-string push call")
	require.Contains(t, ir, "ptr null", "expected injected null pointer argument")
	require.Contains(t, ir, "range_arr_push_own_fail", "expected status fail block for push_own")
	require.Contains(t, ir, "call void @llvm.trap()", "expected trap on push_own failure")
}

func TestCallStatusCheckedTrapExecutesNonZero(t *testing.T) {
	lliPath, err := exec.LookPath("lli")
	if err != nil {
		t.Skip("lli not found on PATH")
	}

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "status_checked_exec_trap", "", ast.NewCode())
	c := NewCompiler(ctx, cc.Compiler.MangledPath, cc)

	failTy := llvm.FunctionType(ctx.Int32Type(), nil, false)
	failFn := llvm.AddFunction(c.Module, "always_fail_status_exec", failTy)
	failEntry := ctx.AddBasicBlock(failFn, "entry")
	c.builder.SetInsertPointAtEnd(failEntry)
	c.builder.CreateRet(llvm.ConstInt(ctx.Int32Type(), 1, false))

	mainTy := llvm.FunctionType(ctx.Int32Type(), nil, false)
	mainFn := llvm.AddFunction(c.Module, "main", mainTy)
	mainEntry := ctx.AddBasicBlock(mainFn, "entry")
	c.builder.SetInsertPointAtEnd(mainEntry)
	c.callStatusChecked(failTy, failFn, nil, "status_checked_exec")
	c.builder.CreateRet(llvm.ConstInt(ctx.Int32Type(), 0, false))

	tempDir := t.TempDir()
	irPath := filepath.Join(tempDir, "trap_exec.ll")
	require.NoError(t, os.WriteFile(irPath, []byte(c.Module.String()), 0o644))

	cmd := exec.Command(lliPath, irPath)
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		t.Fatalf("expected non-zero exit from trap path, got success. output:\n%s", string(out))
	}

	exitErr, ok := runErr.(*exec.ExitError)
	require.True(t, ok, "expected ExitError for non-zero process exit")
	require.NotEqual(t, 0, exitErr.ExitCode(), "trap path should not exit with status 0")
}
