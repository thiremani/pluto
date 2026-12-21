package compiler

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/lexer"
	"github.com/thiremani/pluto/parser"
	"github.com/thiremani/pluto/token"
	"tinygo.org/x/go-llvm"
)

func solveScriptTypes(t *testing.T, ctx llvm.Context, cc *CodeCompiler, name, source string) *TypeSolver {
	t.Helper()
	sc := NewScriptCompiler(ctx, name, mustParseScript(t, source), cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Empty(t, ts.Errors)
	return ts
}

func numberedNames(prefix string, count int) string {
	parts := make([]string, count)
	for i := range count {
		parts[i] = fmt.Sprintf("%s%d", prefix, i)
	}
	return strings.Join(parts, ", ")
}

func TestMutualRecursion(t *testing.T) {
	codeStr := `# define isEven: returns (x, y) = (is-even?, is-odd?)
x, y = isEven(n)
    # recursive step: if n≠0, flip the pair returned by isOdd(n-1); a
    # skipped step leaves the locals empty, and every output is still written
    odd, even = n != 0 isOdd(n - 1)
    x, y = odd, even
    # base case: 0 is even, not odd
    x = n == 1 "no"
    x = n == 0 "yes"

# define isOdd: returns (x, y) = (is-odd?, is-even?)
# this function infers x only through isEven
x, y = isOdd(n)
    # recursive step: if n≠0, flip the pair returned by isEven(n-1)
    even, odd = n != 0 isEven(n - 1)
    x, y = even, odd
    # base case: 0 is not odd, but even
    y = n == 1 "no"
    y = n == 0 "yes"`

	l := lexer.New("TestMutualRecursionCode", codeStr)
	cp := parser.NewCodeParser(l)
	code := cp.Parse()
	require.Empty(t, cp.Errors())

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "test", "", code)
	require.Empty(t, cc.Compile())

	script := `x, y = isEven(3)
x, y`

	sl := lexer.New("TestMutualRecursionScript", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)

	stmt := program.Statements[0].(*ast.LetStatement)
	call := stmt.Value[0].(*ast.CallExpression)
	args := []Type{I64}
	template, isEvenMangled, ok := ts.lookupCallTemplate(call, args)
	require.True(t, ok)
	isEvenFunc := newFunc(call.Function.Value, args, template)
	cc.Compiler.FuncCache[isEvenMangled] = isEvenFunc
	isOddMangled := Mangle(cc.Compiler.MangledPath, "isOdd", args)

	ts.Converging = false
	ts.firstUnresolved = nil
	clear(ts.walkedFuncs)
	require.True(t, ts.TypeFunc(isEvenMangled, template))
	isOddFunc := cc.Compiler.FuncCache[isOddMangled]
	require.NotNil(t, isOddFunc)
	require.True(t, isEvenFunc.AllTypesInferred())
	require.Equal(t, StrKind, isEvenFunc.Sig.OutTypes[0].Kind())
	require.Equal(t, StrKind, isEvenFunc.Sig.OutTypes[1].Kind())
	require.False(t, isOddFunc.AllTypesInferred())
	require.Equal(t, UnresolvedKind, isOddFunc.Sig.OutTypes[0].Kind())
	require.Equal(t, StrKind, isOddFunc.Sig.OutTypes[1].Kind())
	require.NotNil(t, ts.firstUnresolved)
	require.True(t, ts.Converging)

	ts.Converging = false
	ts.firstUnresolved = nil
	clear(ts.walkedFuncs)
	require.True(t, ts.TypeFunc(isEvenMangled, template))
	require.True(t, isOddFunc.AllTypesInferred())
	require.Equal(t, StrKind, isOddFunc.Sig.OutTypes[0].Kind())
	require.Equal(t, StrKind, isOddFunc.Sig.OutTypes[1].Kind())
	require.Nil(t, ts.firstUnresolved)
	require.True(t, ts.Converging)

	ts.TypeScriptFunc(isEvenMangled, template, isEvenFunc)
	require.Empty(t, ts.Errors)
	require.False(t, ts.Converging)
	require.True(t, isEvenFunc.Settled)
	require.True(t, isOddFunc.Settled)

	ts.Solve()
	require.Empty(t, ts.Errors)
	require.Len(t, cc.Compiler.FuncCache, 3)
}

func TestCycles(t *testing.T) {
	codeStr := `# define cyclic recursion
y = f(x)
    y = g(x)

y = g(x)
    y = h(x)

y = h(x)
    y = f(x)`

	l := lexer.New("TestCyclesCode", codeStr)
	cp := parser.NewCodeParser(l)
	code := cp.Parse()

	if errs := cp.Errors(); len(errs) > 0 {
		t.Error(strings.Join(errs, ","))
	}

	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "test", "", code)
	cc.Compile()

	script := `x = 6
y = f(x)
y`
	sl := lexer.New("TestCyclesScript", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	// The exact-key f -> g -> h -> f backedge allocates no new specialization,
	// so ordinary convergence analysis remains responsible even at this limit.
	ts.recLimit.maxFrames = 1
	ts.Solve()

	require.Len(t, ts.Errors, 1)
	// Any cycle member is valid blame, but the token and message must agree.
	blamed := ts.Errors[0].Token.Literal
	require.Contains(t, []string{"f", "g", "h"}, blamed)
	require.Contains(t, ts.Errors[0].Msg, "Function "+blamed+" is not converging. Check for cyclic recursion and that each function has a base case")
}

func TestNoBaseCase(t *testing.T) {
	codeStr := `# define cyclic recursion
y = f(x)
    y = f(x-1)
`

	l := lexer.New("TestNoBaseCaseCode", codeStr)
	cp := parser.NewCodeParser(l)
	code := cp.Parse()

	if errs := cp.Errors(); len(errs) > 0 {
		t.Error(strings.Join(errs, ","))
	}

	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "test", "", code)
	cc.Compile()

	script := `x = 6
y = f(x)
y`
	sl := lexer.New("TestNoBaseCaseScript", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	if len(ts.Errors) != 1 {
		t.Error("Expected a cyclic recursion error, but got none")
	}

	if !strings.Contains(ts.Errors[0].Msg, "Function f is not converging. Check for cyclic recursion and that each function has a base case") {
		t.Errorf("Expected cyclic recursion error, but got: %s", ts.Errors[0].Msg)
	}
}

func TestTypeStructLiteralCanonicalizesToSchema(t *testing.T) {
	code := mustParseCode(t, `p = Person
  : name age height
    "Tejas" 35 184.5
q = Person
  : age
    28
r = Person`)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "canonicalStruct", "", code)
	require.Empty(t, cc.Compile())

	sc := NewScriptCompiler(ctx, t.Name(), &ast.Program{}, cc)
	ts := NewTypeSolver(sc)

	require.Len(t, code.Statements, 3, "expected canonical/full, subset, and empty struct statements")
	qStmt := code.Statements[1].(*ast.StructStatement)
	rStmt := code.Statements[2].(*ast.StructStatement)
	qType := ts.TypeStructLiteral(qStmt.Value)
	rType := ts.TypeStructLiteral(rStmt.Value)

	require.Empty(t, ts.Errors)
	require.Len(t, qType, 1)
	require.Len(t, rType, 1)

	schema, ok := cc.Compiler.StructCache["Person"]
	require.True(t, ok, "expected canonical Person schema")
	require.True(t, TypeEqual(*schema, qType[0]))
	require.True(t, TypeEqual(*schema, rType[0]))
	require.True(t, CanRefineType(qType[0], rType[0]))
}

func TestTypeStructLiteralValidatesAgainstCanonicalSchema(t *testing.T) {
	code := mustParseCode(t, `p = Person
  : name age
    "Tejas" 35`)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "canonicalStructValidation", "", code)
	require.Empty(t, cc.Compile())

	sc := NewScriptCompiler(ctx, t.Name(), &ast.Program{}, cc)
	ts := NewTypeSolver(sc)

	lit := &ast.StructLiteral{
		Token:   token.Token{Type: token.IDENT, Literal: "Person"},
		Headers: []token.Token{{Type: token.IDENT, Literal: "age"}},
		Row: []ast.Expression{
			&ast.StringLiteral{Token: token.Token{Type: token.STRING, Literal: "Ada"}},
		},
	}

	got := ts.TypeStructLiteral(lit)
	require.Len(t, got, 1)
	require.Equal(t, UnresolvedKind, got[0].Kind())
	require.NotEmpty(t, ts.Errors)
	require.Contains(t, ts.Errors[0].Error(), `struct field "age" expects I64, got Str`)
}

func TestTypeStructLiteralWidensStringFieldsFromValues(t *testing.T) {
	code := mustParseCode(t, `p = Person
  : name age
    "Tejas" 35`)

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "structStringFieldWiden", "", code)
	require.Empty(t, cc.Compile())

	sc := NewScriptCompiler(ctx, t.Name(), &ast.Program{}, cc)
	ts := NewTypeSolver(sc)

	lit := &ast.StructLiteral{
		Token:   token.Token{Type: token.IDENT, Literal: "Person"},
		Headers: []token.Token{{Type: token.IDENT, Literal: "name"}},
		Row: []ast.Expression{
			&ast.InfixExpression{
				Token:    token.Token{Type: token.OPERATOR, Literal: token.SYM_CONCAT},
				Left:     &ast.StringLiteral{Token: token.Token{Type: token.STRING, Literal: "Ada"}},
				Operator: token.SYM_CONCAT,
				Right:    &ast.StringLiteral{Token: token.Token{Type: token.STRING, Literal: "!"}},
			},
		},
	}

	got := ts.TypeStructLiteral(lit)
	require.Len(t, got, 1)
	require.Empty(t, ts.Errors)

	structType, ok := got[0].(Struct)
	require.True(t, ok)

	nameIdx := structType.FieldIndex("name")
	require.GreaterOrEqual(t, nameIdx, 0)
	require.True(t, IsStrH(structType.Fields[nameIdx].Type), "provided heap string field should widen field type to StrH")

	dot := &ast.DotExpression{
		Token: token.Token{Type: token.PERIOD, Literal: "."},
		Left:  lit,
		Field: "name",
	}
	dotTypes := ts.TypeDotExpression(dot)
	require.Len(t, dotTypes, 1)
	require.True(t, IsStrH(dotTypes[0]), "dot access should reflect widened field flavor")
}

func TestCollectionTypeErrors(t *testing.T) {
	cases := []struct {
		name        string
		script      string
		expectError string
	}{
		{
			name:        "DuplicateTableHeader",
			script:      "table = [\n  : Name Name\n    \"Ada\" \"A\"\n]",
			expectError: `duplicate table column "Name"`,
		},
		{
			name:        "RaggedTableRow",
			script:      "table = [\n  : Name Score\n    \"Ada\"\n]",
			expectError: "bracket literal row 1 has 1 cells, expected 2",
		},
		{
			name:        "RangedTableCell",
			script:      "i = 0:3\ntable = [\n  : Value\n    i\n]",
			expectError: "table rows require statically sized cells",
		},
		{
			name:        "RangedTableCellInTestedOr",
			script:      "i = 0:3\nf = 2.5\ntable = [\n  : Value\n    ((i > 1 || f < 0.0) && 7)\n]",
			expectError: "table rows require statically sized cells",
		},
		{
			name:        "RaggedArrayRow",
			script:      "arr = [\n    1 0\n    0\n]",
			expectError: "bracket literal row 2 has 1 cells, expected 2",
		},
		{
			name:        "ArrayTypeStaysLockedAfterEmptyReset",
			script:      "arr = [1]\narr = []0\narr = [1.5]",
			expectError: `cannot reassign type to identifier. Old Type: [I64]. New Type: [F64]. Identifier "arr"`,
		},
		{
			name:        "SampleArrayCannotHoldTable",
			script:      "t = [\n  : Name\n    \"Ada\"\n]\nt\nx = []t",
			expectError: "an array cannot hold Table",
		},
		{
			name:        "UndefinedSample",
			script:      "x = []y",
			expectError: "undefined identifier: y",
		},
		{
			// A copy of a typed empty keeps its element type, so it cannot
			// reset a binding of another type.
			name:        "TypedEmptyCopyKeepsItsType",
			script:      "arr = []0\nother = arr\nfloats = [1.5]\nfloats\nfloats = other",
			expectError: `cannot reassign type to identifier. Old Type: [F64]. New Type: [I64]. Identifier "floats"`,
		},
		{
			name:        "Rank2EmptyIsNotRank1Reset",
			script:      "arr = [1]\narr = [[]0]",
			expectError: `cannot reassign type to identifier. Old Type: [I64]. New Type: [[I64]]. Identifier "arr"`,
		},
		{
			name:        "StackRankMismatch",
			script:      "m = [[1 2] [[3 4]]]\nm",
			expectError: "cannot stack rank-1 and rank-2 arrays",
		},
		{
			name:        "StackShapeMismatch",
			script:      "m = [[1 2] [3 4 5]]\nm",
			expectError: "cannot stack arrays with shapes [2] and [3]",
		},
		{
			name:        "MixedScalarAndArrayCells",
			script:      "m = [[1 2] 3]\nm",
			expectError: "cannot mix scalar and array-valued cells in the same array literal",
		},
		{
			name:        "ConcatRankMismatch",
			script:      "flat = [1 2]\nnested = [[3 4] [5 6]]\njoined = flat ⊕ nested\njoined",
			expectError: "cannot concatenate arrays with different ranks: 1 and 2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, tc.name, "", ast.NewCode())
			require.Empty(t, cc.Compile())

			sl := lexer.New(tc.name+".spt", tc.script)
			sp := parser.NewScriptParser(sl)
			program := sp.Parse()
			require.Empty(t, sp.Errors())

			sc := NewScriptCompiler(ctx, t.Name(), program, cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			require.Len(t, ts.Errors, 1)
			require.Contains(t, ts.Errors[0].Msg, tc.expectError)
		})
	}
}

func nestedArrayLiteral(depth int, val string) string {
	return strings.Repeat("[", depth) + val + strings.Repeat("]", depth)
}

// TestUnresolvedCellReportsOnce: a failure that already produced a specific
// error reports nothing further, whether the enclosing levels are literals
// or wrapper expressions.
func TestUnresolvedCellReportsOnce(t *testing.T) {
	cases := []struct {
		name   string
		script string
		column int
	}{
		// "arr = [[[" occupies columns 1-9; the identifier starts at 10.
		{"NestedLiterals", "arr = " + nestedArrayLiteral(3, "missing") + "\narr", 10},
		// "arr = [-[-[-" occupies columns 1-12; the identifier starts at 13.
		{"WrappedNesting", "arr = [-[-[-missing]]]\narr", 13},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, tc.name, "", ast.NewCode())
			require.Empty(t, cc.Compile())
			sc := NewScriptCompiler(ctx, tc.name, mustParseScript(t, tc.script), cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			require.Len(t, ts.Errors, 1)
			require.Equal(t, "undefined identifier: missing", ts.Errors[0].Msg)
			require.Equal(t, 1, ts.Errors[0].Token.Line)
			require.Equal(t, tc.column, ts.Errors[0].Token.Column)
		})
	}
}

// TestSilentUnresolvedCellGetsFallback: a seeded Unresolved identifier types
// without reporting, so the cell gets exactly the generic fallback.
func TestSilentUnresolvedCellGetsFallback(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "silentCell", "", ast.NewCode())
	require.Empty(t, cc.Compile())
	sc := NewScriptCompiler(ctx, "silentCell", mustParseScript(t, "arr = [mystery]\narr"), cc)
	ts := NewTypeSolver(sc)
	Put(ts.Scopes, "mystery", Type(Unresolved{}))
	ts.Solve()

	require.Len(t, ts.Errors, 1)
	require.Equal(t, "bracket literal cell type could not be resolved", ts.Errors[0].Msg)
}

func TestArrayRankLimit(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "arrayRankLimit", "", ast.NewCode())
	require.Empty(t, cc.Compile())

	atLimitProgram := mustParseScript(t, "x = "+nestedArrayLiteral(MaxArrayRank, "1")+"\nx")
	atLimit := NewTypeSolver(NewScriptCompiler(ctx, "atLimit", atLimitProgram, cc))
	atLimit.Solve()
	require.Empty(t, atLimit.Errors)
	info := atLimit.ExprCache[key(atLimit.FuncNameMangled, atLimitProgram.Statements[0].(*ast.LetStatement).Value[0])]
	require.Equal(t, MaxArrayRank, info.OutTypes[0].(Array).Rank)

	// Depth 2000 is the originally reported hang: one positioned error, no
	// cascade from the 1935 enclosing literals.
	const depth = 2000
	sc := NewScriptCompiler(ctx, "aboveLimit", mustParseScript(t, "x = "+nestedArrayLiteral(depth, "1")+"\nx"), cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Len(t, ts.Errors, 1)
	require.Contains(t, ts.Errors[0].Msg, fmt.Sprintf("array rank %d exceeds the current compiler limit of %d", MaxArrayRank+1, MaxArrayRank))
	require.Equal(t, 1, ts.Errors[0].Token.Line)
	// "x = " occupies columns 1-4; bracket k sits at column 4+k, and the
	// rank-(MaxArrayRank+1) literal is bracket depth-MaxArrayRank.
	require.Equal(t, 4+depth-MaxArrayRank, ts.Errors[0].Token.Column)
}

func TestArrayExpressionsPreserveOwnTypes(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	program := mustParseScript(t, `empty = ([]0 + []0) ⊕ [1.5]
mixed = [1] + [2.5]
locked = [1]
locked = []0`)
	cc := NewCodeCompiler(ctx, "arrayOperandTypes", "", ast.NewCode())
	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Empty(t, ts.Errors)

	emptyStmt := program.Statements[0].(*ast.LetStatement)
	emptyOuter := emptyStmt.Value[0].(*ast.InfixExpression)
	emptyInner := emptyOuter.Left.(*ast.InfixExpression)
	emptyInnerType := ts.ExprCache[key(ts.FuncNameMangled, emptyInner)].OutTypes[0].(Array)
	emptyOuterType := ts.ExprCache[key(ts.FuncNameMangled, emptyOuter)].OutTypes[0].(Array)
	require.Equal(t, IntKind, emptyInnerType.ElemType.Kind())
	require.Equal(t, FloatKind, emptyOuterType.ElemType.Kind())

	mixedStmt := program.Statements[1].(*ast.LetStatement)
	mixed := mixedStmt.Value[0].(*ast.InfixExpression)
	mixedLeftType := ts.ExprCache[key(ts.FuncNameMangled, mixed.Left)].OutTypes[0].(Array)
	mixedRightType := ts.ExprCache[key(ts.FuncNameMangled, mixed.Right)].OutTypes[0].(Array)
	mixedType := ts.ExprCache[key(ts.FuncNameMangled, mixed)].OutTypes[0].(Array)
	require.Equal(t, IntKind, mixedLeftType.ElemType.Kind())
	require.Equal(t, FloatKind, mixedRightType.ElemType.Kind())
	require.Equal(t, FloatKind, mixedType.ElemType.Kind())

	resetStmt := program.Statements[3].(*ast.LetStatement)
	resetType := ts.ExprCache[key(ts.FuncNameMangled, resetStmt.Value[0])].OutTypes[0].(Array)
	bindingType := sc.Script.Root.Vars["locked"].(Array)
	require.Equal(t, IntKind, resetType.ElemType.Kind())
	require.Equal(t, IntKind, bindingType.ElemType.Kind())
}

// An empty literal takes its element type from its sample, and an array
// sample adds its rank to the literal's layout axes.
func TestTypedEmptyLiteralTypes(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	program := mustParseScript(t, `ints = []0
floats = []0.0
strings = []""
matrix = [
]0
cube = []matrix
item = 2.5
items = []item
table = [
  : Name("") Score(0)
]
ints, floats, strings, cube, items, table`)
	cc := NewCodeCompiler(ctx, "typedEmpties", "", ast.NewCode())
	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Empty(t, ts.Errors)

	for name, want := range map[string]Type{
		"ints":    Array{ElemType: I64, Rank: 1},
		"floats":  Array{ElemType: F64, Rank: 1},
		"strings": Array{ElemType: StrH{}, Rank: 1},
		"matrix":  Array{ElemType: I64, Rank: 2},
		"cube":    Array{ElemType: I64, Rank: 3},
		"items":   Array{ElemType: F64, Rank: 1},
		"table":   Table{Columns: []TableColumn{{Name: "Name", ElemType: StrH{}}, {Name: "Score", ElemType: I64}}},
	} {
		got := sc.Script.Root.Vars[name]
		require.True(t, TypeEqual(want, got), "%s: got %s, want %s", name, got, want)
	}
}

func TestArrayConcatTypeErrors(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "arrayConcatErrors", "", ast.NewCode())

	cases := []struct {
		name        string
		script      string
		expectError string
	}{
		{
			name:        "StringPlusIntArray",
			script:      "arr1 = [\"foo\" \"bar\"]\narr2 = [1 2]\nres = arr1 + arr2",
			expectError: "unsupported operator",
		},
		{
			name:        "FloatPlusStringArray",
			script:      "arr1 = [1.5 2.5]\narr2 = [\"foo\"]\nres = arr1 + arr2",
			expectError: "unsupported operator",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sl := lexer.New(tc.name+".spt", tc.script)
			sp := parser.NewScriptParser(sl)
			program := sp.Parse()

			sc := NewScriptCompiler(ctx, t.Name(), program, cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			if len(ts.Errors) == 0 {
				t.Fatalf("expected type error for %s, but got none", tc.name)
			}
			last := ts.Errors[len(ts.Errors)-1]
			if !strings.Contains(last.Msg, tc.expectError) {
				t.Fatalf("error message %q does not contain %q", last.Msg, tc.expectError)
			}
		})
	}

	script := "arr1 = [1 2]\narr2 = [3.5 4.5]\nres = arr1 + arr2"
	sl := lexer.New("MixedNumericConcat.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	resType, ok := ts.GetIdentifier("res")
	if !ok {
		t.Fatalf("expected concatenation result type")
	}
	arrType, ok := resType.(Array)
	if !ok {
		t.Fatalf("expected array type, got %T", resType)
	}
	if arrType.ElemType.Kind() != FloatKind {
		t.Fatalf("expected float array result, got %s", arrType.ElemType.String())
	}
}

// A script reports a count mismatch or an unknown call in the words a
// template's text check uses.
func TestScriptSharesTemplateTextMessages(t *testing.T) {
	const pairs = `p, q = Pair(n)
    p, q = n, n + 1

a, b, c = Three(n)
    a, b, c = n, n, n`
	tests := []struct {
		name   string
		script string
		err    string
	}{
		{name: "AssignmentMismatch", script: "a, b = 1\na", err: "assignment mismatch: 2 targets but 1 value"},
		{name: "UndefinedFunction", script: "a = Missing(1)\na", err: "undefined function: Missing"},
		{name: "OperandMismatch", script: "a = Pair(1) * Three(1)\na", err: `operand mismatch: "*" has 2 values on its left but 3 values on its right`},
		{name: "AndOperandMismatch", script: "a = Pair(1 > 0) && Three(1)\na", err: `operand mismatch: "&&" has 2 values on its left but 3 values on its right`},
		{name: "AndDoesNotFold", script: "a = Pair(1) > 0 && 1\na", err: "assignment mismatch: 1 target but 2 values"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, test.name, "", mustParseCode(t, pairs))
			require.Empty(t, cc.Compile())
			sc := NewScriptCompiler(ctx, test.name, mustParseScript(t, test.script), cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			require.NotEmpty(t, ts.Errors)
			require.Equal(t, test.err, ts.Errors[0].Msg)
		})
	}
}

// A script reports an undefined call or an operator whose sides do not line
// up once: the value's count is invalid, and the checks that count values
// skip it.
func TestScriptReportsInvalidCountOnce(t *testing.T) {
	const code = `p, q = Pair(n)
    p, q = n, n + 1

a, b, c = Three(n)
    a, b, c = n, n, n

r = Two(a, b)
    r = a + b`
	tests := []struct {
		name   string
		script string
		errors []string
	}{
		{name: "UndefinedCallInTuple", script: "a, b = Missing(1)\na, b", errors: []string{"undefined function: Missing"}},
		{name: "UndefinedCallBesideAnotherValue", script: "a, b, c = 1, Missing(1)\na, b, c", errors: []string{"undefined function: Missing"}},
		{name: "UndefinedCallInAndCondition", script: "a, b = Missing(1) > 0 && 1\na, b", errors: []string{"undefined function: Missing"}},
		{name: "MismatchInTuple", script: "a, b = Pair(1) + Three(1)\na, b", errors: []string{`operand mismatch: "+" has 2 values on its left but 3 values on its right`}},
		{name: "AndMismatchInTuple", script: "a, b, c = Pair(1 > 0) && Three(1)\na, b, c", errors: []string{`operand mismatch: "&&" has 2 values on its left but 3 values on its right`}},
		{name: "AndMismatchUnderOrInGate", script: "a = Pair(1) > 0 && Three(1) > 0 || 1 > 0  7\na", errors: []string{`operand mismatch: "&&" has 2 values on its left but 3 values on its right`}},
		{name: "OrMismatchInGate", script: "a = Pair(1) > 0 || Three(1) > 0  7\na", errors: []string{`operand mismatch: "||" has 2 values on its left but 3 values on its right`}},
		{name: "MismatchUnderOperator", script: "a, b = (Pair(1) * Three(1)) + Pair(1)\na, b", errors: []string{`operand mismatch: "*" has 2 values on its left but 3 values on its right`}},
		{name: "MismatchUnderPrefix", script: "a, b = -(Pair(1) * Three(1))\na, b", errors: []string{`operand mismatch: "*" has 2 values on its left but 3 values on its right`}},
		{name: "UndefinedCallInArgument", script: "r = Two(Missing(1))\nr", errors: []string{"undefined function: Missing"}},
		{name: "MismatchInArgument", script: "r = Two(Pair(1) * Three(1), 1)\nr", errors: []string{`operand mismatch: "*" has 2 values on its left but 3 values on its right`}},
		{name: "UndefinedCallUnderAnd", script: "a, b = Pair(1) > Pair(0) && Missing(1)\na, b", errors: []string{"undefined function: Missing"}},
		{name: "UndefinedCallUnderPrintedOperator", script: "Missing(1) + Pair(1)", errors: []string{"undefined function: Missing"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, test.name, "", mustParseCode(t, code))
			require.Empty(t, cc.Compile())
			sc := NewScriptCompiler(ctx, test.name, mustParseScript(t, test.script), cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			require.Equal(t, test.errors, extractErrorMessages(ts.Errors))
		})
	}
}

func TestArrayToScalarAssignmentError(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "arrayToScalar", "", ast.NewCode())

	script := "x = 1\nx = [2 3]"
	sl := lexer.New("arrayToScalar.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	if len(ts.Errors) == 0 {
		t.Fatalf("expected type error when assigning array to scalar")
	}
	last := ts.Errors[len(ts.Errors)-1]
	if !strings.Contains(last.Msg, "cannot reassign type") {
		t.Fatalf("unexpected error message: %q", last.Msg)
	}
}

func TestStringBindingInferencePreservesExprTypes(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "stringBindingInference", "", ast.NewCode())

	script := `a = "abc"
a = a ⊕ "d"`
	sl := lexer.New("StringBindingInference.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Empty(t, ts.Errors, "unexpected solver errors: %v", ts.Errors)

	slotType, ok := ts.GetIdentifier("a")
	require.True(t, ok, "expected identifier a")
	require.True(t, IsStrH(slotType), "binding a should widen to StrH")

	bindingType, ok := sc.Script.Root.Vars["a"]
	require.True(t, ok, "expected recorded binding type for a")
	require.True(t, IsStrH(bindingType), "binding map should record StrH for a")

	firstStmt, ok := program.Statements[0].(*ast.LetStatement)
	require.True(t, ok)
	firstInfo := ts.ExprCache[key(ts.FuncNameMangled, firstStmt.Value[0])]
	require.NotNil(t, firstInfo)
	require.True(t, IsStrG(firstInfo.OutTypes[0]), "plain literal expression should remain StrG")

	secondStmt, ok := program.Statements[1].(*ast.LetStatement)
	require.True(t, ok)
	secondExpr, ok := secondStmt.Value[0].(*ast.InfixExpression)
	require.True(t, ok)
	secondInfo := ts.ExprCache[key(ts.FuncNameMangled, secondExpr)]
	require.NotNil(t, secondInfo)
	require.True(t, IsStrH(secondInfo.OutTypes[0]), "concat expression should remain StrH")
}

func TestCallArgumentsUseSettledBindingSlotTypes(t *testing.T) {
	for _, tt := range []struct {
		name   string
		seed   string
		append string
		item   string
		want   Type
	}{
		{"string scalar", `"hello"`, "item", `"abc"`, StrH{}},
		{"array range", "[]0", "[item]", "1:3", Array{ElemType: I64, Rank: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()
			code := mustParseCode(t, fmt.Sprintf(`out, before = Fold(current, item)
    out = current ⊕ %s
    before = current
`, tt.append))
			cc := NewCodeCompiler(ctx, t.Name(), "", code)
			require.Empty(t, cc.Compile())
			source := fmt.Sprintf("value = %s\nvalue, before = Fold(value, %s)\nvalue, before", tt.seed, tt.item)

			for _, run := range []string{"Cold", "Warm"} {
				ts := solveScriptTypes(t, ctx, cc, t.Name()+run, source)
				stmt := ts.ScriptCompiler.Program.Statements[1].(*ast.LetStatement)
				call := stmt.Value[0].(*ast.CallExpression)
				info := ts.ExprCache[key(ts.FuncNameMangled, call)]
				root := ts.ScriptCompiler.Script.Root
				require.True(t, TypeEqual(tt.want, root.Vars["value"]))
				require.True(t, TypeEqual(tt.want, info.CallParamTypes[0]), "call must specialize on the storage used by lowering")
				require.True(t, TypeEqual(tt.want, info.ScalarCallParamTypes[0]))
				require.True(t, TypeEqual(tt.want, info.OutTypes[1]), "copying the input must retain its ownership type")
				argInfo := ts.ExprCache[key(ts.FuncNameMangled, call.Arguments[0])]
				seed := ts.ScriptCompiler.Program.Statements[0].(*ast.LetStatement).Value[0]
				seedInfo := ts.ExprCache[key(ts.FuncNameMangled, seed)]
				require.True(t, TypeEqual(seedInfo.OutTypes[0], argInfo.OutTypes[0]), "argument expressions retain their flow type")
				callee := cc.Compiler.FuncCache[Mangle(cc.Compiler.MangledPath, "Fold", info.CallParamTypes)]
				require.NotNil(t, callee)
				require.True(t, callee.Settled)
			}
		})
	}
}

// A comparison argument that passes on a binding is the slice its own types
// are cached in; specializing the call on the binding's storage must not
// retype it.
func TestComparisonArgumentRetainsFlowType(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	code := mustParseCode(t, `r = Cat(a, b)
    r = a ⊕ b

a, b = Pair(x, y)
    a = x
    b = y
`)
	cc := NewCodeCompiler(ctx, t.Name(), "", code)
	require.Empty(t, cc.Compile())

	ts := solveScriptTypes(t, ctx, cc, t.Name(), "s = \"a\"\nr = Cat(s > Pair(\"\", \"\"))\ns = s ⊕ \"b\"\nr, s")
	call := ts.ScriptCompiler.Program.Statements[1].(*ast.LetStatement).Value[0].(*ast.CallExpression)
	info := ts.ExprCache[key(ts.FuncNameMangled, call)]
	argInfo := ts.ExprCache[key(ts.FuncNameMangled, call.Arguments[0])]

	require.True(t, IsStrH(ts.ScriptCompiler.Script.Root.Vars["s"]))
	require.Len(t, info.CallParamTypes, 2)
	require.Len(t, argInfo.OutTypes, 2)
	for i := range 2 {
		require.True(t, IsStrH(info.CallParamTypes[i]), "call must specialize on the binding's storage")
		require.True(t, IsStrG(argInfo.OutTypes[i]), "argument expressions retain their flow type")
	}
}

func TestLocalSlotRefinementRemanglesNestedCalls(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	code := mustParseCode(t, `out, before = Wrapper(item)
    current = "hello"
    current, previous = Fold(current, item)
    out = current
    before = previous

out, before = Fold(current, item)
    out = current ⊕ "-item"
    before = current
`)
	cc := NewCodeCompiler(ctx, t.Name(), "", code)
	require.Empty(t, cc.Compile())
	wrapperKey := Mangle(cc.Compiler.MangledPath, "Wrapper", []Type{I64})
	foldKey := Mangle(cc.Compiler.MangledPath, "Fold", []Type{StrH{}, I64})
	wrapperTemplate := code.Statements[0].(*ast.FuncStatement)
	call := wrapperTemplate.Body.Statements[1].(*ast.LetStatement).Value[0].(*ast.CallExpression)

	for _, run := range []string{"Cold", "Warm"} {
		ts := solveScriptTypes(t, ctx, cc, t.Name()+run, "value, before = Wrapper(2)\nvalue, before")
		wrapper := cc.Compiler.FuncCache[wrapperKey]
		require.NotNil(t, wrapper)
		require.True(t, wrapper.Settled)
		require.True(t, IsStrH(wrapper.Vars["current"]))
		require.True(t, IsStrH(wrapper.Sig.OutTypes[1]))
		require.Contains(t, cc.Compiler.FuncCache, foldKey)
		info := ts.ExprCache[key(wrapperKey, call)]
		require.True(t, IsStrH(info.CallParamTypes[0]))
		require.True(t, IsStrH(info.OutTypes[1]))
	}
}

func TestHeapWhereStatic(t *testing.T) {
	heapPerson := Struct{Name: "Person", Fields: []StructField{{Name: "name", Type: StrH{}}, {Name: "age", Type: I64}}}
	staticPerson := Struct{Name: "Person", Fields: []StructField{{Name: "name", Type: StrG{}}, {Name: "age", Type: I64}}}

	for _, tt := range []struct {
		name  string
		held  Type
		param Type
		want  bool
	}{
		{"heap string into static", StrH{}, StrG{}, true},
		{"static string into heap", StrG{}, StrH{}, false},
		{"matching strings", StrH{}, StrH{}, false},
		{"heap field into static field", heapPerson, staticPerson, true},
		{"static field into heap field", staticPerson, heapPerson, false},
		{"heap elements into static elements", Array{ElemType: StrH{}, Rank: 1}, Array{ElemType: StrG{}, Rank: 1}, true},
		{"scalar", I64, I64, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, heapWhereStatic(tt.held, tt.param))
		})
	}
}

func TestMergeBindingSlotTypeIsMonotonic(t *testing.T) {
	heapStruct := Struct{Name: "Person", Fields: []StructField{
		{Name: "name", Type: StrH{}},
		{Name: "age", Type: I64},
	}}
	staticStruct := Struct{Name: "Person", Fields: []StructField{
		{Name: "name", Type: StrG{}},
		{Name: "age", Type: I64},
	}}

	for _, tt := range []struct {
		name       string
		oldType    Type
		newType    Type
		mergedType Type
	}{
		{"string widens", StrG{}, StrH{}, StrH{}},
		{"string never narrows", StrH{}, StrG{}, StrH{}},
		{"struct field never narrows", heapStruct, staticStruct, heapStruct},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.True(t, bindingSlotCompatible(tt.oldType, tt.newType))
			merged := mergeBindingSlotType(tt.oldType, tt.newType)
			require.True(t, TypeEqual(tt.mergedType, merged), "got %s, want %s", merged, tt.mergedType)
			require.True(t, bindingSlotCompatible(merged, tt.newType))
			require.True(t, TypeEqual(merged, mergeBindingSlotType(merged, tt.newType)), "joining the same observation twice must be idempotent")
		})
	}

	require.False(t, bindingSlotCompatible(
		heapStruct,
		Struct{Name: "Person", Fields: []StructField{{Name: "name", Type: I64}, {Name: "age", Type: I64}}},
	))
}

func TestFunctionOutputBindingRejectsIncompatibleReassignment(t *testing.T) {
	code := mustParseCode(t, `res = Bad(k)
    res = 1
    res = k != 0 "later"
`)
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "incompatibleOutput", "", code)
	require.Empty(t, cc.Compile())

	sc := NewScriptCompiler(
		ctx,
		t.Name(),
		mustParseScript(t, "value = Bad(0)\nvalue"),
		cc,
	)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Len(t, ts.Errors, 1)
	err := ts.Errors[0]
	require.Equal(t, `cannot reassign type to identifier. Old Type: I64. New Type: Str. Identifier "res"`, err.Msg)
	require.Equal(t, "res", err.Token.Literal)
	require.Equal(t, "test.pt:3:5", err.Token.Location())
}

// A body that reassigns a name between a range and a non-range value, and
// passes the flow checks as written, gets the solver's retype error, as for
// any other type. The per-template pass reads each name by its latest
// assignment: read as a range, r would make res a range output in
// RangeToNonRange.
func TestFunctionRangeRetypeIsReportedBySolver(t *testing.T) {
	tests := []struct {
		name     string
		code     string
		msg      string
		location string
	}{
		{
			name: "RangeToNonRange",
			code: `res = Retype(n)
    r = 0:n
    t = 0
    t = t + r
    r = t + 1
    res = r`,
			msg:      `cannot reassign type to identifier. Old Type: I64:I64:I64. New Type: I64. Identifier "r"`,
			location: "test.pt:5:5",
		},
		{
			name: "NonRangeToRange",
			code: `res = Retype(n)
    r = n
    res = r + 1
    r = 1:n
    res = res + r`,
			msg:      `cannot reassign type to identifier. Old Type: I64. New Type: I64:I64:I64. Identifier "r"`,
			location: "test.pt:4:5",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, test.name, "", mustParseCode(t, test.code))
			require.Empty(t, cc.Compile())

			sc := NewScriptCompiler(ctx, test.name, mustParseScript(t, "value = Retype(4)\nvalue"), cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			require.Len(t, ts.Errors, 1)
			require.Equal(t, test.msg, ts.Errors[0].Msg)
			require.Equal(t, test.location, ts.Errors[0].Token.Location())
		})
	}
}

func TestRangeBoundsCannotDependOnRangeValues(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "rangeBoundsDepend", "", ast.NewCode())

	cases := []struct {
		name        string
		script      string
		expectError string
	}{
		{
			name: "stop depends on range",
			script: `i = 0:3
j = 0:i`,
			expectError: "range stop cannot depend on range values in this scope",
		},
		{
			name: "start depends on range",
			script: `i = 0:3
j = i:5`,
			expectError: "range start cannot depend on range values in this scope",
		},
		{
			name: "step depends on range",
			script: `i = 0:3
j = 0:5:i`,
			expectError: "range step cannot depend on range values in this scope",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sl := lexer.New(tc.name+".spt", tc.script)
			sp := parser.NewScriptParser(sl)
			program := sp.Parse()

			sc := NewScriptCompiler(ctx, t.Name(), program, cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			if len(ts.Errors) == 0 {
				t.Fatalf("expected type error for %s, but got none", tc.name)
			}

			found := false
			for _, err := range ts.Errors {
				if strings.Contains(err.Msg, tc.expectError) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected error containing %q, got: %v", tc.expectError, ts.Errors)
			}
		})
	}
}

// TestRangeBoundErrors: a range reports the first rule its bounds break, once.
// A type error names every bound's type.
func TestRangeBoundErrors(t *testing.T) {
	cases := []struct {
		name   string
		script string
		want   string
	}{
		{"FloatStart", "x = 1.5:3\nx", "range bounds should be Integer. start type: F64, stop type: I64"},
		{"FloatStop", "x = 0:2.5\nx", "range bounds should be Integer. start type: I64, stop type: F64"},
		{"FloatStep", "x = 0:6:2.5\nx", "range bounds should be Integer. start type: I64, stop type: I64, step type: F64"},
		{"NarrowStop", "x = 0:n\nx", "range bounds must have the same type. start type: I64, stop type: I32"},
		{"NarrowStep", "x = 0:6:n\nx", "range bounds must have the same type. start type: I64, stop type: I64, step type: I32"},
		{"ZeroStep", "x = 0:3:0\nx", "range step is 0, so the range would never advance; use a nonzero step"},
		{"NegatedZeroStep", "x = 0:3:-0\nx", "range step is 0, so the range would never advance; use a nonzero step"},
		{"DoublyNegatedZeroStep", "x = 0:3:--0\nx", "range step is 0, so the range would never advance; use a nonzero step"},
		{"ArithmeticZeroStep", "x = 0:3:(2-1-1)\nx", "range step is 0, so the range would never advance; use a nonzero step"},
		{"CancellingZeroStep", "m = 5\nx = 0:3:(m-m)\nx", "range step is 0, so the range would never advance; use a nonzero step"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, tc.name, "", ast.NewCode())
			require.Empty(t, cc.Compile())
			ts := NewTypeSolver(NewScriptCompiler(ctx, tc.name, mustParseScript(t, tc.script), cc))
			// No literal is narrower than I64, so a seeded binding supplies one.
			Put(ts.Scopes, "n", Type(Int{Width: 32}))
			ts.Solve()

			require.Len(t, ts.Errors, 1)
			require.Equal(t, tc.want, ts.Errors[0].Msg)
		})
	}
}

func TestArrayComparisonInValuePositionIsMask(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "arrayComparisonValue", "", ast.NewCode())

	script := "a = [1 2]\nb = [0 3]\nx = a > b"
	sl := lexer.New("arrayComparisonValue.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Empty(t, ts.Errors, "unexpected solver errors: %v", ts.Errors)

	letStmt, ok := program.Statements[2].(*ast.LetStatement)
	require.True(t, ok)
	infix, ok := letStmt.Value[0].(*ast.InfixExpression)
	require.True(t, ok)

	info := ts.ExprCache[key(ts.FuncNameMangled, infix)]
	require.NotNil(t, info)
	require.Len(t, info.CompareModes, 1, "should have one compare mode entry")
	require.Equal(t, CondArray, info.CompareModes[0], "array comparison in value position should be tagged as element-wise mask (CondArray)")
}

func TestArrayConditionEmitsSingleDiagnostic(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "arrayConditionDiagnostic", "", ast.NewCode())

	script := "cond = [1 2]\nx = cond 5"
	sl := lexer.New("arrayConditionDiagnostic.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Len(t, ts.Errors, 1, "array-valued statement condition should emit one diagnostic")
	require.Contains(t, ts.Errors[0].Msg, "statement condition must produce a scalar value, not an array")
}

func TestMixedArrayScalarStatementConditionRejected(t *testing.T) {
	ctx := llvm.NewContext()
	// MixSA returns (scalar, array); the array cell is the second slot, so the
	// gate's array cell is caught only by checking every cell, not just the first.
	// Such a gate would otherwise silently drop the array comparison at lowering.
	code := "s, arr = MixSA(x)\n    s = x\n    arr = [x x + 1]"
	cc := NewCodeCompiler(ctx, "mixedArrayStmtCond", "", mustParseCode(t, code))
	require.Empty(t, cc.Compile())

	script := "y = MixSA(5) > MixSA(3)  100"
	sl := lexer.New("mixedArrayStmtCond.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	found := false
	for _, err := range ts.Errors {
		if strings.Contains(err.Msg, "statement condition must produce a scalar value, not an array") {
			found = true
			break
		}
	}
	require.Truef(t, found, "expected array-cell rejection, got: %v", ts.Errors)
}

func TestChainedTupleComparisonTypes(t *testing.T) {
	ctx := llvm.NewContext()
	// Pair returns two values; a chained comparison over them (Pair < Pair > Pair)
	// resolves per slot — each slot chains like a single-value comparison — so
	// the solver accepts it and types both outputs.
	code := "p, q = Pair(x, y)\n    p = x\n    q = y"
	cc := NewCodeCompiler(ctx, "chainedTupleCmp", "", mustParseCode(t, code))
	require.Empty(t, cc.Compile())

	script := "a, b = Pair(5, 7) < Pair(4, 9) > Pair(2, 6)"
	sl := lexer.New("chainedTupleCmp.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Emptyf(t, ts.Errors, "chained tuple comparison should type cleanly, got: %v", ts.Errors)
}

func TestInnerFallbackOrTupleComparisonTypes(t *testing.T) {
	ctx := llvm.NewContext()
	// A value-position || nested in a multi-return comparison operand
	// (Pair(5 > 2 || 7, 9) > Pair(1, 1)) resolves during extraction like any
	// other per-slot condition, so the solver accepts it.
	code := "p, q = Pair(x, y)\n    p = x\n    q = y"
	cc := NewCodeCompiler(ctx, "innerOrTupleCmp", "", mustParseCode(t, code))
	require.Empty(t, cc.Compile())

	script := "px, py = Pair(5 > 2 || 7, 9) > Pair(1, 1)"
	sl := lexer.New("innerOrTupleCmp.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Emptyf(t, ts.Errors, "inner-|| tuple comparison should type cleanly, got: %v", ts.Errors)
}

func TestInnerAndOrInTupleComparisonTypes(t *testing.T) {
	ctx := llvm.NewContext()
	// A &&/|| composition nested in a multi-return comparison operand
	// (Pair((1 > 0 && 0 > 1) || 7, 9) > Pair(1, 1)) resolves during extraction
	// like any other per-slot condition, so the solver accepts it.
	code := "p, q = Pair(x, y)\n    p = x\n    q = y"
	cc := NewCodeCompiler(ctx, "innerAndOrTupleCmp", "", mustParseCode(t, code))
	require.Empty(t, cc.Compile())

	script := "px, py = Pair(1 > 0 && 0 > 1 || 7, 9) > Pair(1, 1)"
	sl := lexer.New("innerAndOrTupleCmp.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Emptyf(t, ts.Errors, "inner &&/|| tuple comparison should type cleanly, got: %v", ts.Errors)
}

func TestFunctionBodyRejectionEmittedOnce(t *testing.T) {
	ctx := llvm.NewContext()
	// Function bodies are re-typed on every solver fixpoint pass; a rejection
	// inside one must be emitted exactly once — not duplicated per pass, and
	// with no spurious "not converging" cascade.
	code := "r = BadOr(x)\n    r = x || 2"
	cc := NewCodeCompiler(ctx, "badOrFunc", "", mustParseCode(t, code))
	require.Empty(t, cc.Compile())

	script := "m = BadOr(5)\n\"-m\""
	sl := lexer.New("badOrFunc.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Lenf(t, ts.Errors, 1, "function-body rejection should emit exactly one diagnostic, got: %v", ts.Errors)
	require.Contains(t, ts.Errors[0].Msg, "logical OR in value position requires a conditional left operand")
}

func TestScalarConditionEmitsTypeDiagnostic(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "scalarConditionDiagnostic", "", ast.NewCode())

	script := "cond = 5\nx = cond [1]"
	sl := lexer.New("scalarConditionDiagnostic.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Len(t, ts.Errors, 1, "scalar-valued statement condition should emit one diagnostic")
	require.Contains(t, ts.Errors[0].Msg, "statement condition must be a comparison, an index read or a bare range/array-selection driver, got I64")
}

// TestSelectionDriverDiagnostic pins the selection a gate takes as a driver: a
// bare range indexing an array that drives no range. A selection by a range
// expression, or from an array that drives a range of its own, is rejected.
func TestSelectionDriverDiagnostic(t *testing.T) {
	cases := []struct {
		name   string
		script string
	}{
		{"IndexNotBareRange", "arr = [1 2 3]\nw = 0:3\nn = 0\nn = arr[w + 1] n + 1\nn"},
		{"ArrayDrivesRange", "arr = [1 2 3]\nw = 0:3\nj = 0:2\nn = 0\nn = (arr + w)[j] n + 1\nn"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, tc.name, "", ast.NewCode())
			require.Empty(t, cc.Compile())
			sc := NewScriptCompiler(ctx, tc.name, mustParseScript(t, tc.script), cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			require.Len(t, ts.Errors, 1)
			require.Contains(t, ts.Errors[0].Msg, "statement condition must be a comparison, an index read or a bare range/array-selection driver, got I64")
		})
	}
}

func TestLogicalAndDiagnostics(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cases := []struct {
		name        string
		code        string
		script      string
		expectError string
	}{
		{
			// The left of a value-position && must be able to fail, or the
			// gate is dead.
			name:        "LeftMustBeFailable",
			script:      "n = 5\nx = n && 10",
			expectError: "logical AND in value position requires a conditional left operand",
		},
		{
			// A failed bound empties its range rather than failing the value
			// around it.
			name:        "RangeBoundCannotFailItsValue",
			script:      "n = 3\nx = (0:(n > 0) + 0) && 99",
			expectError: "logical AND in value position requires a conditional left operand",
		},
		{
			// An always-yielding || (a > 0 || a always yields a value) cannot
			// gate a &&.
			name:        "UnfailableOrLeftRejected",
			script:      "a = 1\nx = (a > 0 || a) && 7",
			expectError: "logical AND in value position requires a conditional left operand",
		},
		{
			// Wrapping an always-yielding || in arithmetic does not make it
			// failable.
			name:        "WrappedUnfailableOrLeftRejected",
			script:      "a = 1\nx = ((a > 0 || a) + 1) && 7",
			expectError: "logical AND in value position requires a conditional left operand",
		},
		{
			// An && chain ends in its value however it is grouped, so a
			// chain grouped to the right cannot gate either.
			name:        "RightGroupedChainLeftRejected",
			script:      "a = 1\nx = (a > 0 && (a > 1 && 5)) && 7",
			expectError: "logical AND in value position requires a conditional left operand",
		},
		{
			// An array lane is a mask (a value, not a boolean), so it cannot
			// gate: folding or zipping would silently ignore it — the same
			// rule anyArrayCell enforces for statement gates.
			name:        "MixedArrayLaneRejected",
			code:        "s, arr = MixSA(x)\n    s = x\n    arr = [x x + 1]",
			script:      "y = MixSA(5) > MixSA(3) && 3",
			expectError: "logical AND condition must produce scalar values, not an array",
		},
		{
			// A && is a valid failable left operand of a value-position ||;
			// the fallback's type must still match the yielded value's.
			name:        "AndOrFallbackTypeMismatch",
			script:      "a = 1\nx = a > 0 && 10 || \"s\"",
			expectError: "logical OR value operands must have matching output types, got I64 and Str",
		},
		{
			// An && only tested gates on its final side too, so that side
			// may not be an array either.
			name:        "TestedAndArrayFinalRejected",
			script:      "a = [1 2]\nb = [3 4]\nn = 1\nx = (n > 0 && (a + b[9])) && 7",
			expectError: "logical AND condition must produce scalar values, not an array",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			codeAST := ast.NewCode()
			if strings.TrimSpace(tc.code) != "" {
				codeAST = mustParseCode(t, tc.code)
			}
			cc := NewCodeCompiler(ctx, tc.name, "", codeAST)
			require.Empty(t, cc.Compile())

			sl := lexer.New(tc.name+".spt", tc.script)
			sp := parser.NewScriptParser(sl)
			program := sp.Parse()
			require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

			sc := NewScriptCompiler(ctx, t.Name(), program, cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			found := false
			for _, err := range ts.Errors {
				if strings.Contains(err.Msg, tc.expectError) {
					found = true
					break
				}
			}
			require.Truef(t, found, "expected error containing %q, got: %v", tc.expectError, ts.Errors)
		})
	}
}

func TestLogicalOrDiagnostics(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cases := []struct {
		name        string
		code        string
		script      string
		expectError string
	}{
		{
			name:        "ValueOrRequiresConditionalLeft",
			script:      "x = 1 || 2",
			expectError: "logical OR in value position requires a conditional left operand",
		},
		{
			// A failed bound empties its range rather than failing the value
			// around it, as for a range built before the statement.
			name:        "RangeBoundCannotFailItsValue",
			script:      "n = 3\nx = (0:(n > 0) + 0) || 99",
			expectError: "logical OR in value position requires a conditional left operand",
		},
		{
			name:        "FallbackTypesMustMatch",
			script:      "a = 1\nx = a > 0 || \"fallback\"",
			expectError: "logical OR value operands must have matching output types, got I64 and Str",
		},
		{
			name:        "UnfailableFallbackLeftRejected",
			script:      "a = 1\nx = (a > 0 || a) || 7",
			expectError: "logical OR in value position requires a conditional left operand",
		},
		{
			name:        "WrappedUnfailableFallbackLeftRejected",
			script:      "a = 1\nx = ((a > 0 || a) + 1) || 7",
			expectError: "logical OR in value position requires a conditional left operand",
		},
		{
			// || binds tighter than arithmetic, so a calculation meant for a
			// branch leaves || a left operand that cannot fail; the error
			// names it.
			name:        "RegroupedFallbackNamesLeftOperand",
			script:      "b = 5\nx = b > 2 && 10 + 2 * 3 || 7",
			expectError: "logical OR in value position requires a conditional left operand, but its left operand is 3 (|| binds tighter than arithmetic)",
		},
		{
			name:        "RegroupedFallbackInFunctionBody",
			code:        "r = Pick(b)\n    r = 0\n    r = b > 2 && 10 + 2 || 7",
			script:      "m = Pick(5)\nm",
			expectError: "logical OR in value position requires a conditional left operand, but its left operand is 2 (|| binds tighter than arithmetic)",
		},
		{
			// Conditions are value-position now, so `a > 0 || b` is a fallback whose
			// `b` arm always yields — the gate can never fail, which is rejected.
			name:        "ConditionWithUnconditionalFallbackCannotGate",
			script:      "a = 1\nb = 2\nx = a > 0 || b 7",
			expectError: "statement condition can never fail",
		},
		{
			// Same, but deeper: only the final arm of the || chain is unconditional,
			// so the whole chain still always yields and cannot gate.
			name:        "DeepOrChainUnconditionalFinalArmCannotGate",
			script:      "a = 1\nb = 2\nc = 3\nx = a > 0 || b > 5 || c 7",
			expectError: "statement condition can never fail",
		},
		{
			// A comparison reads its operands' values, even as a gate's
			// condition, so an || there must agree on a type.
			name:        "ComparedOrTypesMustMatch",
			script:      "a = [1 2]\nb = [1.5 2.5]\nx = 0\nx = (a[0] || b[0]) > 5  7",
			expectError: "logical OR value operands must have matching output types, got I64 and F64",
		},
		{
			// An || only tested needs no type its sides agree on, but an
			// array side yields a mask, a value, which nothing tests.
			name:        "TestedOrArrayLeftRejected",
			script:      "a = [1 2]\nb = [3 4]\nn = 1\nx = ((a + b[9]) || n > 0) && 7",
			expectError: "logical OR condition must produce scalar values, not an array",
		},
		{
			name:        "TestedOrArrayRightRejected",
			script:      "a = [1 2]\nb = [3 4]\nn = 1\nx = (n > 0 || (a + b[9])) && 7",
			expectError: "logical OR condition must produce scalar values, not an array",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			codeAST := ast.NewCode()
			if strings.TrimSpace(tc.code) != "" {
				codeAST = mustParseCode(t, tc.code)
			}
			cc := NewCodeCompiler(ctx, tc.name, "", codeAST)
			require.Empty(t, cc.Compile())

			sl := lexer.New(tc.name+".spt", tc.script)
			sp := parser.NewScriptParser(sl)
			program := sp.Parse()
			require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

			sc := NewScriptCompiler(ctx, t.Name(), program, cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			found := false
			for _, err := range ts.Errors {
				if strings.Contains(err.Msg, tc.expectError) {
					found = true
					break
				}
			}
			require.Truef(t, found, "expected error containing %q, got: %v", tc.expectError, ts.Errors)
		})
	}
}

// TestReadAsCondition pins one rule wherever only whether a value yields is
// read: an index read without a range can fail there, as a condition can: in
// a gate and its conjuncts (bare, as the parser takes any gate), an && or ||
// left side (also wrapped, or ending an || before it), and the last side of a
// tested ||. A side only a ranged read can fail, a format width's range
// included, and a read in a literal's cell, which zero-fills, stay errors.
func TestReadAsCondition(t *testing.T) {
	const orMsg = "logical OR in value position requires a conditional left operand, but its left operand is "
	cases := []struct {
		name   string
		script string
		want   string // empty when the script types cleanly
	}{
		{"Gate", "arr = [1 2]\nx = 4\nx = arr[9] 7\nx", ""},
		{"GateConjunct", "arr = [1 2]\nn = 3\nx = 4\nx = arr[9] && n > 0 7\nx", ""},
		{"AndLeft", "arr = [1 2]\nx = arr[9] && 5\nx", ""},
		{"TestedOrLast", "arr = [1 2]\nn = 3\nx = (n > 5 || arr[9]) && 5\nx", ""},
		{"Read", "arr = [1 2]\nx = arr[9] || -1\nx", ""},
		{"Chain", "arr = [1 2]\nx = arr[9] || arr[8] || -1\nx", ""},
		{"ChainGroupedRight", "arr = [1 2]\nx = arr[9] || (arr[8] || -1)\nx", ""},
		{"ChainAfterComparison", "arr = [1 2]\nn = 3\nx = n > 5 || arr[9] || -1\nx", ""},
		{"WrappedRead", "arr = [1 2]\nx = (arr[9] + 1) || -1\nx", ""},
		{"RangedRead", "arr = [1 2]\ni = 0:5\nx = arr[i] || -1\nx", orMsg + "arr[i]"},
		{"WrappedRangedRead", "arr = [1 2]\ni = 0:5\nx = (arr[i] + 1) || -1\nx", orMsg + "(arr[i] + 1)"},
		{"FormatWidthRangedRead", "k = 1:4\nn = 3\nx = Make(\"-n%(-k)d\")[0] || -1\nx", orMsg + "Make(\"-n%(-k)d\")[0]"},
		{"ChainPastValue", "arr = [1 2]\nx = (arr[9] || 5) || 7\nx", orMsg + "(arr[9] || 5)"},
		{"ReadInCell", "arr = [1 2]\nx = [arr[9]] || [7]\nx", orMsg + "[arr[9]]"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, tc.name, "", mustParseCode(t, "a = Make(s)\n    _ = s\n    a = [0 1]"))
			require.Empty(t, cc.Compile())
			sc := NewScriptCompiler(ctx, tc.name, mustParseScript(t, tc.script), cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			if tc.want == "" {
				require.Empty(t, ts.Errors)
				return
			}
			require.Len(t, ts.Errors, 1)
			require.Contains(t, ts.Errors[0].Msg, tc.want)
		})
	}
}

// TestLogicalChainGrouping: an && or || chain is conditions followed by one
// value however it is grouped. A value where a condition belongs is one error
// at the operator after it, and a chain of conditions types cleanly.
func TestLogicalChainGrouping(t *testing.T) {
	const andMsg = "logical AND in value position requires a conditional left operand"
	const orMsg = "logical OR in value position requires a conditional left operand, but its left operand is "
	const orNote = " (|| binds tighter than arithmetic)"
	const unusedMsg = "logical AND whose value is never used requires a conditional last operand, but its last operand is "
	cases := []struct {
		name   string
		script string
		msg    string // empty when the chain types cleanly
		column int
	}{
		// The operator after 7 starts at column 20 when the chain groups to
		// the left, and at 19 when it groups to the right.
		{"AndValueGroupedLeft", "n = 1\nx = ((n > 0) && 7) && 8\nx", andMsg, 20},
		{"AndValueGroupedRight", "n = 1\nx = (n > 0) && (7 && 8)\nx", andMsg, 19},
		{"OrValueGroupedLeft", "n = 1\nx = ((n > 0) || 7) || 8\nx", orMsg + "((n > 0) || 7)" + orNote, 20},
		{"OrValueGroupedRight", "n = 1\nx = (n > 0) || (7 || 8)\nx", orMsg + "7" + orNote, 19},

		// A value in the middle of a longer chain: the && after the bare n.
		{"AndMiddleValueGroupedLeft", "n = 1\nx = ((n > 0 && n) && n > 0) && 9\nx", andMsg, 19},
		{"AndMiddleValueGroupedRight", "n = 1\nx = n > 0 && (n && (n > 0 && 9))\nx", andMsg, 17},

		{"AndConditionsGroupedLeft", "n = 1\nx = ((n > 0) && (n > 1)) && 8\nx", "", 0},
		{"AndConditionsGroupedRight", "n = 1\nx = (n > 0) && ((n > 1) && 8)\nx", "", 0},
		{"OrConditionsGroupedLeft", "n = 1\nx = ((n > 0) || (n > 1)) || 8\nx", "", 0},
		{"OrConditionsGroupedRight", "n = 1\nx = (n > 0) || ((n > 1) || 8)\nx", "", 0},

		// An && whose value is never used, in a gate or before another &&'s
		// last operand, must end in an operand that can fail, a read included,
		// or in a range, however its chain is grouped; the && before that
		// operand is reported.
		{"UnusedAndEndsInValue", "n = 1\nx = (n > 0 && 5 || n > 1) && 7\nx", unusedMsg + "5", 12},
		{"UnusedAndGroupedRight", "n = 1\nx = (n > 0 && (n > 1 && 5) || n > 2) && 7\nx", unusedMsg + "5", 22},
		{"UnusedAndEndsInFallback", "n = 1\nx = ((n > 0 && (n < 0 || 0)) || n < 0) && 7\nx", unusedMsg + "((n < 0) || 0)", 13},
		{"UnusedAndInGate", "n = 1\nx = n > 9 || n > 0 && n 5\nx", unusedMsg + "n", 20},
		{"UnusedAndInLastOperand", "n = 1\nx = n > 9 || (n > 0 && (n > 1 || (n > 2 && n))) 7\nx", unusedMsg + "n", 41},
		{"UsedAndEndsInValue", "n = 1\nx = n > 0 && 5 || 7\nx", "", 0},
		{"UnusedAndEndsInRead", "arr = [1 2]\nx = (arr[0] > 0 && arr[9] || arr[1] > 0) && 7\nx", "", 0},

		// A range the last operand reads keeps it, a format width's included,
		// even in a block literal's cells, which range discovery does not
		// walk. A root whose typing reported an error is not checked, so that
		// error stands alone: an undefined name, or a table whose short row
		// left a cell untyped.
		{"UnusedAndEndsInFormatRange", "n = 1\nr = 0:3\nc = [((n > 0 && (\"-n%(-r)d\" ⊕ \"x\")) || \"b\" > \"z\") && 7]\nc", "", 0},
		{"UnusedAndEndsInFormatRangeInBlock", "n = 1\nr = 1:4\nc = [([\n    [(n > 0 && \"-n%(-r)d\" || \"b\" > \"z\") && 7]\n][0][0][0]) + r]\nc", "", 0},
		{"UnusedAndOverUndefinedName", "n = 1\nx = (n > 0 && (m > 0) || n > 1) && 7\nx", "undefined identifier: m", 16},
		{"UnusedAndInMalformedTable", "n = 1\nt = [\n  : X Y\n    (n > 0 && 3)\n]\nt", "bracket literal row 1 has 1 cells, expected 2", 5},
		{"UnusedAndEndsInRange", "n = 1\nr = 0:3\nc = [(n > 0 && r || n > 9) && 7]\nc", "", 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, tc.name, "", ast.NewCode())
			require.Empty(t, cc.Compile())
			sc := NewScriptCompiler(ctx, tc.name, mustParseScript(t, tc.script), cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			if tc.msg == "" {
				require.Empty(t, ts.Errors)
				return
			}
			require.Len(t, ts.Errors, 1)
			require.Equal(t, tc.msg, ts.Errors[0].Msg)
			require.Equal(t, 2, ts.Errors[0].Token.Line)
			require.Equal(t, tc.column, ts.Errors[0].Token.Column)
		})
	}
}

// A range inside an array literal in the last operand of an && whose value is
// never used drives nothing: a collector consumes it, and range discovery does
// not enter a block literal's cells. The operand reads none, and the &&
// decides nothing.
func TestUnusedAndEndsInCallOverArrayLiteral(t *testing.T) {
	const unusedMsg = "logical AND whose value is never used requires a conditional last operand, but its last operand is "
	cases := []struct {
		name    string
		script  string
		operand string
	}{
		{"Collector", "n = 1\nr = 0:3\nx = (n > 0 && Head([r]) || n > 9) && 7\nx", "Head([r])"},
		{"BlockCell", "n = 1\nr = 1:4\nx = (n > 0 && Take([\n    \"-n%(-r)d\"\n]) || n > 9) && 7\nx", "Take([\n    \"-n%(-r)d\"\n])"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			code := mustParseCode(t, "s = Head(a)\n    s = 0\n    s = a[0]\n\nt = Take(a)\n    _ = a\n    t = 3")
			cc := NewCodeCompiler(ctx, tc.name, "", code)
			require.Empty(t, cc.Compile())
			sc := NewScriptCompiler(ctx, tc.name, mustParseScript(t, tc.script), cc)
			ts := NewTypeSolver(sc)
			ts.Solve()

			require.Len(t, ts.Errors, 1)
			require.Equal(t, unusedMsg+tc.operand, ts.Errors[0].Msg)
			require.Equal(t, 3, ts.Errors[0].Token.Line)
			require.Equal(t, 12, ts.Errors[0].Token.Column)
		})
	}
}

func TestScalarArrayComparisonInValuePositionIsMask(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "scalarArrayComparisonValue", "", ast.NewCode())

	script := "a = [1 2]\nx = 3 > a"
	sl := lexer.New("scalarArrayComparisonValue.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Empty(t, ts.Errors, "unexpected solver errors: %v", ts.Errors)

	letStmt, ok := program.Statements[1].(*ast.LetStatement)
	require.True(t, ok)
	infix, ok := letStmt.Value[0].(*ast.InfixExpression)
	require.True(t, ok)

	info := ts.ExprCache[key(ts.FuncNameMangled, infix)]
	require.NotNil(t, info)
	require.Len(t, info.CompareModes, 1, "should have one compare mode entry")
	require.Equal(t, CondArray, info.CompareModes[0], "scalar-array comparison in value position should be tagged as element-wise mask (CondArray)")

	outArr, ok := info.OutTypes[0].(Array)
	require.True(t, ok, "expected scalar-array mask output type to be array")
	require.Equal(t, IntKind, outArr.ElemType.Kind(), "scalar-array mask should keep scalar LHS element type")
}

func TestArrayLiteralRangesRecording(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "arrayLiteralRanges", "", ast.NewCode())

	script := `idx = 0:5
res = [idx]`

	sl := lexer.New("ArrayLiteralRanges", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Empty(t, ts.Errors)

	letStmt, ok := program.Statements[1].(*ast.LetStatement)
	require.True(t, ok)

	arrLit, ok := letStmt.Value[0].(*ast.ArrayLiteral)
	require.True(t, ok)

	info := ts.ExprCache[key(ts.FuncNameMangled, arrLit)]
	require.NotNil(t, info)
	require.Empty(t, info.Ranges)
	require.Len(t, info.CollectRanges, 1)
	require.NotNil(t, info.Rewrite)
	require.IsType(t, &ast.ArrayLiteral{}, info.Rewrite)
}

// A bare range assigned without a gate is the range itself: a name copies it,
// beside other values too. Under a gate the value is a computation, so the
// range iterates whether or not the condition names it. A main marker
// formats the range it names.
func TestBareRangeAssignmentsCopyOnlyWithoutAGate(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "bareRangeCopies", "", ast.NewCode())
	program := mustParseScript(t, `source = 0:5
copy = (source)
last = source + 0
outer = 0:2
gatedName = outer < 2 source
filtered = source > 2 source
pairCopy, pairSum = source, source + 0
marked = "v -source"
gatedLiteral = outer < 2 0:3`)

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Emptyf(t, ts.Errors, "unexpected type errors: %v", ts.Errors)

	for _, name := range []string{"source", "copy", "pairCopy"} {
		typ, ok := ts.GetIdentifier(name)
		require.Truef(t, ok, "expected %s binding", name)
		require.Equal(t, Range{Iter: I64}, typ)
	}
	for _, name := range []string{"last", "gatedName", "filtered", "pairSum", "gatedLiteral"} {
		typ, ok := ts.GetIdentifier(name)
		require.Truef(t, ok, "expected %s binding", name)
		require.Equal(t, I64, typ)
	}

	copyExpr := program.Statements[1].(*ast.LetStatement).Value[0]
	copyInfo := ts.ExprCache[key(ts.FuncNameMangled, copyExpr)]
	require.False(t, copyInfo.HasRanges)
	require.Empty(t, copyInfo.Ranges)
	require.Nil(t, copyInfo.Rewrite)

	gatedNameExpr := program.Statements[4].(*ast.LetStatement).Value[0]
	gatedNameInfo := ts.ExprCache[key(ts.FuncNameMangled, gatedNameExpr)]
	require.Equal(t, []Type{I64}, gatedNameInfo.OutTypes)
	gatedDrivers := make([]string, len(gatedNameInfo.Ranges))
	for i, driver := range gatedNameInfo.Ranges {
		gatedDrivers[i] = driver.Name
	}
	require.ElementsMatch(t, []string{"outer", "source"}, gatedDrivers)

	filteredExpr := program.Statements[5].(*ast.LetStatement).Value[0]
	filteredInfo := ts.ExprCache[key(ts.FuncNameMangled, filteredExpr)]
	require.Equal(t, []Type{I64}, filteredInfo.OutTypes)
	require.Len(t, filteredInfo.Ranges, 1)
	require.Equal(t, "source", filteredInfo.Ranges[0].Name)

	markedExpr := program.Statements[7].(*ast.LetStatement).Value[0]
	markedInfo := ts.ExprCache[key(ts.FuncNameMangled, markedExpr)]
	require.False(t, markedInfo.HasRanges)
	require.Empty(t, markedInfo.Ranges)
}

// A string's width and precision operands drive in the order they appear,
// and a main marker formats its range without driving.
func TestSpecifierDriversFollowTextOrder(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "specifierOrder", "", ast.NewCode())
	program := mustParseScript(t, `n = 1.5
w = 1:3
p = 2:4
j = 7:9
s = "|-n%(-w).(-p)f| -j"
t = "-j |-n%(-p).(-w)f|"`)

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Emptyf(t, ts.Errors, "unexpected type errors: %v", ts.Errors)

	for i, want := range [][]string{{"w", "p"}, {"p", "w"}} {
		lit := program.Statements[4+i].(*ast.LetStatement).Value[0]
		info := ts.ExprCache[key(ts.FuncNameMangled, lit)]
		drivers := make([]string, len(info.Ranges))
		for k, driver := range info.Ranges {
			drivers[k] = driver.Name
		}
		require.Equal(t, want, drivers)
	}
}

func TestRangedArrayAccessTypesAsElementStream(t *testing.T) {
	ctx := llvm.NewContext()
	code := ast.NewCode()
	cc := NewCodeCompiler(ctx, "rangedArrayAccessTyping", "", code)
	cc.Compile()

	script := "arr = [1 2 3]\nvalue = arr[0:2]\nsum = 0\nsum = sum + arr[0:2]"
	sl := lexer.New("RangedArrayAccessTyping.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	valueType, ok := ts.GetIdentifier("value")
	require.True(t, ok, "expected value identifier")
	value, ok := valueType.(Int)
	require.Truef(t, ok, "expected ranged access to finalize as Int, got %T", valueType)
	require.EqualValues(t, 64, value.Width)

	valueStmt := program.Statements[1].(*ast.LetStatement)
	valueExpr := valueStmt.Value[0].(*ast.ArrayRangeExpression)
	valueInfo := ts.ExprCache[key(ts.FuncNameMangled, valueExpr)]
	require.Equal(t, []Type{Int{Width: 64}}, valueInfo.OutTypes)
	require.Len(t, valueInfo.Ranges, 1)

	sumType, ok := ts.GetIdentifier("sum")
	require.True(t, ok, "expected sum identifier")
	sumInt, ok := sumType.(Int)
	require.Truef(t, ok, "expected sum to be Int, got %T", sumType)
	require.EqualValues(t, 64, sumInt.Width)
}

func TestImmediateArraySelectionUsesCallScopedArrayRange(t *testing.T) {
	ctx := llvm.NewContext()
	code := mustParseCode(t, `out = Identity(x)
    out = x`)
	cc := NewCodeCompiler(ctx, "callScopedArrayRange", "", code)
	require.Empty(t, cc.Compile())

	program := mustParseScript(t, `i = 0:2
arr = [1 2 3]
value = Identity(arr[i])
arr[i]`)
	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Emptyf(t, ts.Errors, "unexpected type errors: %v", ts.Errors)

	valueStmt := program.Statements[2].(*ast.LetStatement)
	call := valueStmt.Value[0].(*ast.CallExpression)
	callInfo := ts.ExprCache[key(ts.FuncNameMangled, call)]
	require.True(t, callInfo.LoopInside)
	require.Equal(t, []Type{I64}, callInfo.ScalarCallParamTypes)
	require.Len(t, callInfo.CallParamTypes, 1)

	arrayRange, ok := callInfo.CallParamTypes[0].(ArrayRange)
	require.Truef(t, ok, "expected call-only ArrayRange, got %T", callInfo.CallParamTypes[0])
	require.Equal(t, Array{ElemType: I64, Rank: 1}, arrayRange.Array)
	require.Equal(t, Range{Iter: I64}, arrayRange.Range)

	selection := call.Arguments[0].(*ast.ArrayRangeExpression)
	require.Equal(t, []Type{I64}, ts.ExprCache[key(ts.FuncNameMangled, selection)].OutTypes,
		"the source expression must remain element-typed outside the call ABI")
	valueType, ok := ts.GetIdentifier("value")
	require.True(t, ok)
	require.Equal(t, I64, valueType)

	printCall := program.Statements[3].(*ast.PrintStatement).Expression
	printInfo := ts.ExprCache[key(ts.FuncNameMangled, printCall)]
	require.False(t, printInfo.LoopInside, "print must consume the selection at the caller")
	require.Equal(t, []Type{I64}, printInfo.CallParamTypes)
}

// A selection reading none of its call's destinations keeps the callee's loop,
// beside an argument that names a destination or a later value's target. Either
// placement gives these calls the same result, so only the solver shows it.
func TestSelectionReadingNoDestinationKeepsCallScopedArrayRange(t *testing.T) {
	ctx := llvm.NewContext()
	code := mustParseCode(t, `out = Shrink(arr, v)
    out = [v + arr[0]]`)
	cc := NewCodeCompiler(ctx, "keepsCallScopedArrayRange", "", code)
	require.Empty(t, cc.Compile())

	program := mustParseScript(t, `a = [10 20 30 40 50 60 70 80]
snap = a
a = Shrink(a, snap[0:8])
x, a = Shrink(a, a[0:8]), [5]`)
	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Emptyf(t, ts.Errors, "unexpected type errors: %v", ts.Errors)

	for _, index := range []int{2, 3} {
		stmt := program.Statements[index].(*ast.LetStatement)
		callInfo := ts.ExprCache[key(ts.FuncNameMangled, stmt.Value[0])]
		require.Truef(t, callInfo.LoopInside, "%s should keep the callee's loop", stmt)
		_, ok := callInfo.CallParamTypes[1].(ArrayRange)
		require.Truef(t, ok, "%s should pass an ArrayRange, got %T", stmt, callInfo.CallParamTypes[1])
	}
}

func TestArrayIndexRejectsI1(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "arrayIndexI1", "", ast.NewCode())

	script := "arr = [1 2 3]\nvalue = arr[idx]"
	sl := lexer.New("ArrayIndexRejectsI1.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	Put(ts.Scopes, "idx", Type(Int{Width: 1}))
	ts.Solve()

	require.NotEmpty(t, ts.Errors, "expected type error for I1 array index")

	found := false
	for _, err := range ts.Errors {
		if strings.Contains(err.Msg, "array index cannot be I1") {
			found = true
			break
		}
	}
	require.True(t, found, "expected I1 array index error, got: %v", ts.Errors)
}

func TestArrayIndexAllowsWiderIntKinds(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "arrayIndexI32", "", ast.NewCode())

	script := "arr = [1 2 3]\nvalue = arr[idx]"
	sl := lexer.New("ArrayIndexAllowsWiderIntKinds.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	Put(ts.Scopes, "idx", Type(Int{Width: 32}))
	ts.Solve()
	require.Empty(t, ts.Errors, "unexpected solver errors for wider integer index: %v", ts.Errors)
}

func TestArrayRangeIndexRequiresI64Iter(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "arrayRangeIndexI64", "", ast.NewCode())

	script := "arr = [1 2 3]\nvalue = arr[idx]"
	sl := lexer.New("ArrayRangeIndexRequiresI64Iter.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	Put(ts.Scopes, "idx", Type(Range{Iter: Int{Width: 1}}))
	ts.Solve()

	require.NotEmpty(t, ts.Errors, "expected type error for non-I64 array range index iterator")

	found := false
	for _, err := range ts.Errors {
		if strings.Contains(err.Msg, "range-valued array index expects an I64 iterator") {
			found = true
			break
		}
	}
	require.True(t, found, "expected I64 array range iterator error, got: %v", ts.Errors)
}

func TestPrefixRewriteCopiesOutTypes(t *testing.T) {
	ctx := llvm.NewContext()
	cc := NewCodeCompiler(ctx, "prefixRewriteCopy", "", ast.NewCode())

	script := "x = -(0:3)"
	sl := lexer.New("PrefixRewriteCopy.spt", script)
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors(), "unexpected parse errors: %v", sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Empty(t, ts.Errors, "unexpected solver errors: %v", ts.Errors)

	letStmt, ok := program.Statements[0].(*ast.LetStatement)
	require.True(t, ok)
	prefix, ok := letStmt.Value[0].(*ast.PrefixExpression)
	require.True(t, ok)

	origInfo := ts.ExprCache[key(ts.FuncNameMangled, prefix)]
	require.NotNil(t, origInfo)
	rewPrefix, ok := origInfo.Rewrite.(*ast.PrefixExpression)
	require.True(t, ok, "expected rewritten prefix expression")

	rewInfo := ts.ExprCache[key(ts.FuncNameMangled, rewPrefix)]
	require.NotNil(t, rewInfo)
	require.NotEmpty(t, origInfo.OutTypes)
	require.NotEmpty(t, rewInfo.OutTypes)

	origBefore := origInfo.OutTypes[0]
	rewInfo.OutTypes[0] = Float{Width: 64}
	require.Equal(t, origBefore, origInfo.OutTypes[0], "rewritten prefix OutTypes must not alias original")
}

// TmpCounter observes leaf walks because the leaf contains one range literal.
func closureLeafWalks(t *testing.T, depth, callSites int) int {
	t.Helper()

	var b strings.Builder
	for i := range depth {
		fmt.Fprintf(&b, "res = F%d(k)\n    a = F%d(k)\n    b = F%d(k + 1)\n    res = a + b\n\n", i, i+1, i+1)
	}
	fmt.Fprintf(&b, "res = F%d(k)\n    res = k + (0:2)\n", depth)

	l := lexer.New("TestFuncClosureCode", b.String())
	cp := parser.NewCodeParser(l)
	code := cp.Parse()
	require.Empty(t, cp.Errors())

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "test", "", code)
	require.Empty(t, cc.Compile())

	var script strings.Builder
	for i := range callSites {
		fmt.Fprintf(&script, "v%d = F0(%d)\nv%d\n", i, i, i)
	}
	sl := lexer.New("TestFuncClosureScript", script.String())
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	// An acyclic chain never starts a recursive specialization region, regardless
	// of its call depth or the recursive-region test limit.
	ts.recLimit.maxFrames = 1
	ts.Solve()

	require.Empty(t, ts.Errors)
	require.Len(t, cc.Compiler.FuncCache, depth+2)
	return ts.TmpCounter
}

func TestFuncClosureWalksEachSpecializationOnce(t *testing.T) {
	shallow := closureLeafWalks(t, 8, 1)
	require.Positive(t, shallow, "TmpCounter must still track leaf body walks")

	deep := closureLeafWalks(t, 16, 1)
	require.Equal(t, shallow, deep, "leaf walks must not grow with call-graph depth")

	repeated := closureLeafWalks(t, 8, 8)
	require.Equal(t, shallow, repeated, "leaf walks must not grow with script call sites")
}

func TestRecursiveGrowthLimitReportsActiveChain(t *testing.T) {
	const testLimit = 3

	for _, tt := range []struct {
		name       string
		code       string
		script     string
		chainStart string
	}{
		{
			name: "direct",
			code: `res = Grow(x)
    res = Grow([x])
`,
			script:     "v = Grow(1)\nv",
			chainStart: "Grow(I64) -> Grow(Array_t1_I64)",
		},
		{
			name: "mutual",
			code: `res = Left(x)
    res = Right([x])

res = Right(x)
    res = Left(x)
`,
			script:     "v = Left(1)\nv",
			chainStart: "Left(I64) -> Right(Array_t1_I64) -> Left(Array_t1_I64)",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()
			cc := NewCodeCompiler(ctx, t.Name(), "", mustParseCode(t, tt.code))
			require.Empty(t, cc.Compile())

			sc := NewScriptCompiler(ctx, t.Name(), mustParseScript(t, tt.script), cc)
			ts := NewTypeSolver(sc)
			ts.recLimit.maxFrames = testLimit
			ts.Solve()

			require.Len(t, ts.Errors, 1)
			require.Contains(t, ts.Errors[0].Msg,
				fmt.Sprintf("recursive specialization resource limit exceeded (limit %d active specialization frames in one recursive inference region)", testLimit))
			require.Contains(t, ts.Errors[0].Msg, tt.chainStart)

			cacheEntriesBeforeRetry := len(cc.Compiler.FuncCache)
			retrySC := NewScriptCompiler(ctx, t.Name()+"Retry", mustParseScript(t, tt.script), cc)
			retryTS := NewTypeSolver(retrySC)
			retryTS.recLimit.maxFrames = testLimit
			retryTS.Solve()

			require.Len(t, retryTS.Errors, 1)
			require.Contains(t, retryTS.Errors[0].Msg,
				fmt.Sprintf("recursive specialization resource limit exceeded (limit %d active specialization frames in one recursive inference region)", testLimit))
			require.Len(t, cc.Compiler.FuncCache, cacheEntriesBeforeRetry+1,
				"a retry may add its script root but must not ratchet the rejected function closure")
		})
	}
}

func TestRecursiveFailureStopsSiblingRewalks(t *testing.T) {
	const testLimit = 3

	code := mustParseCode(t, `res = Grow(x)
    res = Grow([x])
`)

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, t.Name(), "", code)
	require.Empty(t, cc.Compile())

	script := "value = Grow(1) + Grow([1]) + Grow([[1]]) + Grow([[[1]]])\nvalue"
	sc := NewScriptCompiler(ctx, t.Name(), mustParseScript(t, script), cc)
	ts := NewTypeSolver(sc)
	ts.recLimit.maxFrames = testLimit
	ts.Solve()

	require.Len(t, ts.Errors, 1, "later calls in the statement must not rewalk the failed unsettled closure")
	require.Contains(t, ts.Errors[0].Msg, "recursive specialization resource limit exceeded")
	require.NotContains(t, ts.Errors[0].Msg, "not converging")
}

func growingMutualCycleCode(templateCount int) string {
	var code strings.Builder
	for index := range templateCount {
		next := (index + 1) % templateCount
		argument := "x"
		if next == 0 {
			argument = "[x]"
		}
		fmt.Fprintf(&code, "res = Cycle%d(x)\n    res = Cycle%d(%s)\n\n", index, next, argument)
	}

	return code.String()
}

func TestMutualGrowthSharesRecursiveLimit(t *testing.T) {
	const templateCount = 6
	const testLimit = 10

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "wideMutualGrowth", "", mustParseCode(t, growingMutualCycleCode(templateCount)))
	require.Empty(t, cc.Compile())

	sc := NewScriptCompiler(ctx, t.Name(), mustParseScript(t, "value = Cycle0(1)\nvalue"), cc)
	ts := NewTypeSolver(sc)
	ts.recLimit.maxFrames = testLimit
	ts.Solve()

	require.Len(t, ts.Errors, 1)
	require.Contains(t, ts.Errors[0].Msg,
		fmt.Sprintf("recursive specialization resource limit exceeded (limit %d active specialization frames in one recursive inference region)", testLimit))
	require.Contains(t, ts.Errors[0].Msg, "Cycle0(I64)")
	require.LessOrEqual(t, len(cc.Compiler.FuncCache), testLimit+1,
		"the recursive-region limit must not multiply by the number of templates in the cycle")
}

func traceSpecializationFrame(name string, typ Type) specializationFrame {
	template := &ast.FuncStatement{Token: token.Token{Literal: name}}

	return specializationFrame{
		mangled:  Mangle(MangleDirPath("trace", ""), name, []Type{typ}),
		template: template,
	}
}

func TestSpecializationTraceIsBounded(t *testing.T) {
	active := make([]specializationFrame, 20)
	for i := range active {
		active[i] = traceSpecializationFrame(fmt.Sprintf("F%d", i), I64)
	}

	trace := formatSpecializationChain(active, traceSpecializationFrame("F20", I64))
	require.Contains(t, trace, "F0(I64)")
	require.Contains(t, trace, "13 specializations omitted")
	require.NotContains(t, trace, "F1(I64)")
	require.Contains(t, trace, "F20(I64)")
}

func TestSpecializationTracePluralizesOmissions(t *testing.T) {
	active := make([]specializationFrame, 8)
	for i := range active {
		active[i] = traceSpecializationFrame(fmt.Sprintf("F%d", i), I64)
	}

	trace := formatSpecializationChain(active, traceSpecializationFrame("F8", I64))
	require.NotContains(t, trace, "omitted")
	require.Equal(t, 8, strings.Count(trace, " -> "))
	require.Equal(t, "... 1 specialization omitted ...", specializationOmission(1))
	require.Equal(t, "... 2 specializations omitted ...", specializationOmission(2))
}

func TestSpecializationTraceCapsIndividualFrames(t *testing.T) {
	name := strings.Repeat("LongName", maxSpecializationFrameRunes)
	display := specializationDisplay(traceSpecializationFrame(name, I64))

	require.LessOrEqual(t, len([]rune(display)), maxSpecializationFrameRunes)
	require.True(t, strings.HasSuffix(display, "..."))
}

const fixedRankRecursionSource = `res = FixedRank(x)
    "-x"
    res = 0
    nested = FixedRank([[1]])
    res = res + nested
`

func TestRecursiveGrowthReachesFixedClosure(t *testing.T) {
	code := mustParseCode(t, fixedRankRecursionSource)

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "fixedRankRecursion", "", code)
	require.Empty(t, cc.Compile())

	solveScriptTypes(t, ctx, cc, t.Name(), "v = FixedRank(1)\nv")
	require.Contains(t, cc.Compiler.FuncCache, Mangle(cc.Compiler.MangledPath, "FixedRank", []Type{I64}))
	require.Contains(t, cc.Compiler.FuncCache, Mangle(cc.Compiler.MangledPath, "FixedRank", []Type{
		Array{ElemType: I64, Rank: 2},
	}))
}

func TestRecursiveLimitCountsColdDiscovery(t *testing.T) {
	const testLimit = 1

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	coldCC := NewCodeCompiler(ctx, "fixedRankColdLimit", "", mustParseCode(t, fixedRankRecursionSource))
	require.Empty(t, coldCC.Compile())
	coldSC := NewScriptCompiler(ctx, t.Name()+"Cold", mustParseScript(t, "value = FixedRank(1)\nvalue"), coldCC)
	coldTS := NewTypeSolver(coldSC)
	coldTS.recLimit.maxFrames = testLimit
	coldTS.Solve()
	require.Len(t, coldTS.Errors, 1, "a cold type-changing re-entry consumes recursive discovery work")
	require.Contains(t, coldTS.Errors[0].Msg, "recursive specialization resource limit exceeded")

	warmCC := NewCodeCompiler(ctx, "fixedRankWarmLimit", "", mustParseCode(t, fixedRankRecursionSource))
	require.Empty(t, warmCC.Compile())
	tailSC := NewScriptCompiler(ctx, t.Name()+"Tail", mustParseScript(t, "value = FixedRank([[1]])\nvalue"), warmCC)
	tailTS := NewTypeSolver(tailSC)
	tailTS.recLimit.maxFrames = testLimit
	tailTS.Solve()
	require.Empty(t, tailTS.Errors)

	tailMangled := Mangle(warmCC.Compiler.MangledPath, "FixedRank", []Type{
		Array{ElemType: I64, Rank: 2},
	})
	require.Contains(t, warmCC.Compiler.FuncCache, tailMangled)
	require.True(t, warmCC.Compiler.FuncCache[tailMangled].Settled)

	warmSC := NewScriptCompiler(ctx, t.Name()+"Warm", mustParseScript(t, "value = FixedRank(1)\nvalue"), warmCC)
	warmTS := NewTypeSolver(warmSC)
	warmTS.recLimit.maxFrames = testLimit
	warmTS.Solve()
	require.Empty(t, warmTS.Errors,
		"a settled tail consumes no cold specialization-discovery work")
}

func TestFinitePolymorphicRecursionIsAccepted(t *testing.T) {
	code := mustParseCode(t, `res = Outer(x)
    res = 0
    inner = Inner([x])
    res = res + inner

res = Inner(xs)
    res = 0
    outer = Outer(xs[0])
    res = res + outer
`)

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "finitePolymorphicRecursion", "", code)
	require.Empty(t, cc.Compile())

	solveScriptTypes(t, ctx, cc, t.Name(), "v = Outer(1)\nv")
	require.Contains(t, cc.Compiler.FuncCache, Mangle(cc.Compiler.MangledPath, "Outer", []Type{I64}))
	require.Contains(t, cc.Compiler.FuncCache, Mangle(cc.Compiler.MangledPath, "Inner", []Type{
		Array{ElemType: I64, Rank: 1},
	}))
}

func TestRecursiveLimitPrecedesCacheAllocation(t *testing.T) {
	code := mustParseCode(t, `res = Identity(x)
    res = x
`)

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "recursiveSpecializationLimit", "", code)
	require.Empty(t, cc.Compile())

	program := mustParseScript(t, "v = Identity(1)\nv")
	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)

	call := program.Statements[0].(*ast.LetStatement).Value[0].(*ast.CallExpression)
	template, mangled, ok := ts.lookupCallTemplate(call, []Type{I64})
	require.True(t, ok)
	ts.recLimit.maxFrames = 3
	for rank := 1; rank <= ts.recLimit.maxFrames; rank++ {
		ts.recLimit.push(specializationFrame{
			mangled: Mangle(cc.Compiler.MangledPath, "Identity", []Type{
				Array{ElemType: I64, Rank: rank},
			}),
			template: template,
		})
	}
	ts.InferFuncTypes(call, []Type{I64}, mangled, template)

	require.Len(t, ts.Errors, 1)
	require.Contains(t, ts.Errors[0].Msg,
		"recursive specialization resource limit exceeded (limit 3 active specialization frames in one recursive inference region)")
	require.Contains(t, ts.Errors[0].Msg, "active signature chain: Identity(Array_t1_I64)")
	require.Contains(t, ts.Errors[0].Msg, "Identity(I64)")
	require.Equal(t, call.Function.Token, ts.Errors[0].Token)
	require.Equal(t, "Identity", ts.Errors[0].Token.Literal)
	require.Equal(t, call.Function.Token.Location(), ts.Errors[0].Token.Location())
	require.NotContains(t, cc.Compiler.FuncCache, mangled, "the rejected specialization must not enter the shared cache")
}

func flatSpecializationCode(count int) string {
	var code strings.Builder
	for i := range count {
		fmt.Fprintf(&code, "res = Flat%d(x)\n    res = x\n\n", i)
	}

	return code.String()
}

func flatSpecializationScript(start, end int) string {
	var script strings.Builder
	for i := start; i < end; i++ {
		fmt.Fprintf(&script, "Flat%d(%d)\n", i, i)
	}

	return script.String()
}

func TestRecursiveLimitAllowsFlatBreadth(t *testing.T) {
	const specializationCount = 300
	const warmCount = 100

	ctx := llvm.NewContext()
	defer ctx.Dispose()

	coldCC := NewCodeCompiler(ctx, "flatSpecializationsCold", "", mustParseCode(t, flatSpecializationCode(specializationCount)))
	require.Empty(t, coldCC.Compile())
	coldSC := NewScriptCompiler(ctx, t.Name()+"Cold", mustParseScript(t, flatSpecializationScript(0, specializationCount)), coldCC)
	require.Empty(t, coldSC.Compile(), "a cold script may instantiate more than 256 unrelated functions")

	warmCC := NewCodeCompiler(ctx, "flatSpecializationsWarm", "", mustParseCode(t, flatSpecializationCode(specializationCount)))
	require.Empty(t, warmCC.Compile())
	warmingSC := NewScriptCompiler(ctx, t.Name()+"Warming", mustParseScript(t, flatSpecializationScript(0, warmCount)), warmCC)
	require.Empty(t, warmingSC.Compile())

	warmedSC := NewScriptCompiler(ctx, t.Name()+"Warmed", mustParseScript(t, flatSpecializationScript(0, specializationCount)), warmCC)
	require.Empty(t, warmedSC.Compile(), "warming sibling specializations must not change acceptance")
}

func TestScalarCompanionPreservesRecursiveBudget(t *testing.T) {
	code := mustParseCode(t, `res = Scale(x)
    res = x * 3
`)

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "scalarCompanionGuard", "", code)
	require.Empty(t, cc.Compile())

	program := mustParseScript(t, `arr = [10 20 30]
i = 0:3
scaled = [Scale(arr[i])]
scaled`)
	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.recLimit.maxFrames = 1
	ts.Solve()
	require.Empty(t, ts.Errors)

	scaledStmt := program.Statements[2].(*ast.LetStatement)
	collector := scaledStmt.Value[0].(*ast.ArrayLiteral)
	call := collector.Rows[0][0].(*ast.CallExpression)
	callInfo := ts.ExprCache[key(ts.FuncNameMangled, call)]
	require.NotNil(t, callInfo)

	primaryMangled := Mangle(cc.Compiler.MangledPath, "Scale", callInfo.CallParamTypes)
	scalarMangled := Mangle(cc.Compiler.MangledPath, "Scale", []Type{I64})
	require.True(t, callInfo.ScalarCallVariantEnsured)
	require.Contains(t, cc.Compiler.FuncCache, primaryMangled)
	require.Contains(t, cc.Compiler.FuncCache, scalarMangled)
	template, ok := cc.lookupFuncTemplate("Scale", 1)
	require.True(t, ok)
	require.NotEqual(t,
		specializationDisplay(specializationFrame{mangled: primaryMangled, template: template}),
		specializationDisplay(specializationFrame{mangled: scalarMangled, template: template}),
		"diagnostic frames must retain the actual specialization key when body parameter types collapse")
}

func TestNonConvergingCalleeIsBlamed(t *testing.T) {
	codeStr := `y = m(x)
    y = bad(x)

y = bad(x)
    y = bad(x-1)
`
	l := lexer.New("TestBlameCode", codeStr)
	cp := parser.NewCodeParser(l)
	code := cp.Parse()
	require.Empty(t, cp.Errors())

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "test", "", code)
	require.Empty(t, cc.Compile())

	sl := lexer.New("TestBlameScript", "x = 6\ny = m(x)\ny")
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Len(t, ts.Errors, 1)
	require.Contains(t, ts.Errors[0].Msg, "Function bad is not converging")
	require.Equal(t, 4, ts.Errors[0].Token.Line, "must point at bad's definition, not the root's")
}

// A recursive body can use its own call's result before a solver pass has
// typed it: checks on that result wait for the pass that types it (#122).
func TestRecursiveResultTypesOnLaterPass(t *testing.T) {
	cases := []struct {
		name   string
		code   string
		script string
		want   map[string]Type
	}{
		{
			name: "IndexedResult",
			code: `y = Tally(n)
    y = [n]
    y = n > 0 [Tally(n - 1)[0] + 1]`,
			script: "t = Tally(3)\nt",
			want:   map[string]Type{"t": Array{ElemType: I64, Rank: 1}},
		},
		{
			// The index is typed even while the target waits: range
			// handling reads the type of every node in the index.
			name: "IndexIntoWaitingResult",
			code: `y = Count(n)
    y = [0]
    y = n > 0 Count(n - 1) ⊕ [Count(n - 1)[n - 1] + 1]`,
			script: "c = Count(3)\nc",
			want:   map[string]Type{"c": Array{ElemType: I64, Rank: 1}},
		},
		{
			name: "ResultAsIndex",
			code: `y = Hop(arr, n)
    y = 0
    y = n > 0 arr[Hop(arr, n - 1)]`,
			script: "hops = [2 0 1]\nh = Hop(hops, 3)\nh",
			want:   map[string]Type{"h": I64},
		},
		{
			name: "ResultField",
			code: `ada = Person
  : name age
    "Ada" 36

p = Keep(q, n)
    p = q
    prior = n > 0 Keep(q, n - 1)
    p = prior.age > 0 prior`,
			script: "k = Keep(ada, 2)\nage = k.age\nage",
			want:   map[string]Type{"age": I64},
		},
		{
			name: "RangeStart",
			code: `y = Down(n)
    y = n
    prior = n > 0 Down(n - 1)
    k = prior:5
    y = y + k`,
			script: "v = Down(3)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			name: "RangeStop",
			code: `y = Tri(n)
    y = n
    prior = n > 0 Tri(n - 1)
    k = 0:prior
    y = y + k`,
			script: "v = Tri(3)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			name: "RangeStep",
			code: `y = Skip(n)
    y = n
    prior = n > 0 Skip(n - 1)
    k = 0:6:(prior + 1)
    y = y + k`,
			script: "v = Skip(3)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			name: "OrLeftOperand",
			code: `y = Clamp(x, n)
    prior = n > 0 Clamp(x - 1, n - 1)
    y = prior > 2 || x`,
			script: "v = Clamp(5, 2)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			name: "AndLeftOperand",
			code: `y = Gate(x, n)
    y = x
    prior = n > 0 Gate(x - 1, n - 1)
    y = prior > 2 && x + 10`,
			script: "v = Gate(5, 2)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			// Skipping the pending cell would type the column I64 first,
			// and the float the result promotes it to could not follow.
			name: "PendingCellKeepsItsColumn",
			code: `y, z = Mixed(n)
    y = 0.5
    prior, _ = n > 0 Mixed(n - 1)
    tab = [
      : a
        1
        prior
    ]
    t = tab.a[0]
    z = t`,
			script: "half, first = Mixed(2)\nhalf, first",
			want:   map[string]Type{"half": F64, "first": F64},
		},
		{
			name: "OtherColumnStaysTyped",
			code: `y = Pick(n, x)
    prior = n > 0 Pick(n - 1, x)
    tab = [
      : a b
        prior x
    ]
    t = tab.b[0]
    y = t`,
			script: "v = Pick(2, 7)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			name: "InfixOperandWaits",
			code: `y = Bump(n, x)
    y = x
    prior = n > 0 Bump(n - 1, x)
    tab = [
      : a
        prior
    ]
    col = tab.a + 1
    y = n > 0 col[0] + x`,
			script: "v = Bump(2, 5)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			name: "InfixRightOperandWaits",
			code: `y = BumpRight(n, x)
    y = x
    prior = n > 0 BumpRight(n - 1, x)
    tab = [
      : a
        prior
    ]
    col = 1 + tab.a
    y = n > 0 col[0] + x`,
			script: "v = BumpRight(2, 5)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			name: "PrefixOperandWaits",
			code: `y = Flip(n, x)
    y = x
    prior = n > 0 Flip(n - 1, x)
    tab = [
      : a
        prior
    ]
    col = -tab.a
    y = n > 0 col[0] + x`,
			script: "v = Flip(2, 5)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			name: "OrOperandWaits",
			code: `y = Pad(n, x)
    prior = n > 0 Pad(n - 1, x)
    tab = [
      : a
        prior
    ]
    col = x > 3 && tab.a || [x]
    t = col[0] + 1
    y = t`,
			script: "v = Pad(2, 5)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			name: "OrRightOperandWaits",
			code: `y = PadRight(n, x)
    prior = n > 0 PadRight(n - 1, x)
    tab = [
      : a
        prior
    ]
    col = x > 3 && [x] || tab.a
    t = col[0] + 1
    y = t`,
			script: "v = PadRight(2, 5)\nv",
			want:   map[string]Type{"v": I64},
		},
		{
			// A pending column is a partly typed array: indexing it still
			// types the index.
			name: "IndexIntoPendingColumn",
			code: `y = ColumnAt(n, x)
    y = x
    prior = n > 0 ColumnAt(n - 1, x)
    tab = [
      : a
        prior
        x
    ]
    y = n > 0 tab.a[n - 1] + 1`,
			script: "v = ColumnAt(2, 5)\nv",
			want:   map[string]Type{"v": I64},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, tc.name, "", mustParseCode(t, tc.code))
			require.Empty(t, cc.Compile())
			ts := solveScriptTypes(t, ctx, cc, tc.name, tc.script)

			for name, want := range tc.want {
				got, ok := ts.GetIdentifier(name)
				require.True(t, ok, name)
				require.Equal(t, want, got, name)
			}
		})
	}
}

// A check on a non-converging callee's result waits instead of failing, so
// the error blames the callee rather than the caller's use of its result.
func TestNonConvergingCalleeIsBlamedThroughCheckedUse(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "test", "", mustParseCode(t, `y = m(x)
    t = bad(x)[0]
    y = t

y = bad(x)
    y = bad(x - 1)`))
	require.Empty(t, cc.Compile())

	ts := NewTypeSolver(NewScriptCompiler(ctx, t.Name(), mustParseScript(t, "x = 6\ny = m(x)\ny"), cc))
	ts.Solve()

	require.Len(t, ts.Errors, 1)
	require.Contains(t, ts.Errors[0].Msg, "Function bad is not converging")
	require.Equal(t, 5, ts.Errors[0].Token.Line, "must point at bad's definition, not the index in m")
}

// A check that waited for a recursive result still runs once the result is
// typed, and names the type it settled on.
func TestRecursiveResultChecksRunOnceTyped(t *testing.T) {
	cases := []struct {
		name   string
		code   string
		script string
		want   string
	}{
		{
			name: "RangeBound",
			code: `y = R(n)
    y = 0.5
    prior = n > 0 R(n - 1)
    k = 0:prior
    y = y + k`,
			script: "v = R(3)\nv",
			want:   "range bounds should be Integer. start type: I64, stop type: F64",
		},
		{
			name: "RangeStep",
			code: `y = R(n)
    y = 0.5
    prior = n > 0 R(n - 1)
    k = 0:6:prior
    y = y + k`,
			script: "v = R(3)\nv",
			want:   "range bounds should be Integer. start type: I64, stop type: I64, step type: F64",
		},
		{
			name: "FieldAccess",
			code: `y = R(n)
    y = n
    prior = n > 0 R(n - 1)
    y = y + prior.age`,
			script: "v = R(3)\nv",
			want:   "field access expects a struct or table value, got I64",
		},
		{
			name: "ArrayTarget",
			code: `y = R(n)
    y = n
    prior = n > 0 R(n - 1)
    y = prior[0]`,
			script: "v = R(3)\nv",
			want:   "array access target is not an array",
		},
		{
			name: "ArrayIndex",
			code: `y = R(arr, n)
    y = 0.5
    prior = n > 0 R(arr, n - 1)
    y = arr[prior]`,
			script: "v = R([1.5 2.5], 3)\nv",
			want:   "array index expects an integer or range, got F64",
		},
		{
			name: "OrLeftOperand",
			code: `y = R(n)
    prior = n > 0 R(n - 1)
    y = prior || n`,
			script: "v = R(3)\nv",
			want:   "logical OR in value position requires a conditional left operand, but its left operand is prior (|| binds tighter than arithmetic)",
		},
		{
			name: "AndLeftOperand",
			code: `y = R(n)
    y = n
    prior = n > 0 R(n - 1)
    y = prior && n`,
			script: "v = R(3)\nv",
			want:   "logical AND in value position requires a conditional left operand",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, tc.name, "", mustParseCode(t, tc.code))
			require.Empty(t, cc.Compile())
			ts := NewTypeSolver(NewScriptCompiler(ctx, tc.name, mustParseScript(t, tc.script), cc))
			ts.Solve()

			require.NotEmpty(t, ts.Errors)
			require.Equal(t, tc.want, ts.Errors[0].Msg)
		})
	}
}

// A table cell that reports an error is skipped rather than leaving its
// column pending, so an access in the same statement adds no second error.
func TestFailedTableCellReportsOnce(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()

	cc := NewCodeCompiler(ctx, "failedTableCell", "", ast.NewCode())
	require.Empty(t, cc.Compile())
	ts := NewTypeSolver(NewScriptCompiler(ctx, "failedTableCell", mustParseScript(t, "x = [\n  : a\n    missing\n    1\n].a[0]\nx"), cc))
	ts.Solve()

	require.Len(t, ts.Errors, 1)
	require.Equal(t, "undefined identifier: missing", ts.Errors[0].Msg)
}

// An access types its index even when its target fails, so the index reports
// its own errors and its conditions count for || and &&.
func TestFailedArrayTargetStillTypesIndex(t *testing.T) {
	cases := []struct {
		name   string
		script string
		want   []string
	}{
		{"NotAnArray", "x = 5[zz]\nx", []string{"array access target is not an array", "undefined identifier: zz"}},
		{"ConditionInIndex", "x = 5[2 > 1] || 0\nx", []string{"array access target is not an array"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := llvm.NewContext()
			defer ctx.Dispose()

			cc := NewCodeCompiler(ctx, tc.name, "", ast.NewCode())
			require.Empty(t, cc.Compile())
			ts := NewTypeSolver(NewScriptCompiler(ctx, tc.name, mustParseScript(t, tc.script), cc))
			ts.Solve()

			var msgs []string
			for _, err := range ts.Errors {
				msgs = append(msgs, err.Msg)
			}
			require.Equal(t, tc.want, msgs)
		})
	}
}

// A settled specialization must carry its variable types across scripts (#71).
func TestWarmFuncCacheReusesVars(t *testing.T) {
	codeStr := `res = Reset(k)
    i = 0:2
    "-i"
    a = [10 20 30]
    a = k > 0 []0
    res = a ⊕ [7]

res = OuterReset(k)
    res = Reset(k)
`
	l := lexer.New("TestWarmCode", codeStr)
	cp := parser.NewCodeParser(l)
	code := cp.Parse()
	require.Empty(t, cp.Errors())

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "test", "", code)
	require.Empty(t, cc.Compile())

	resetMangled := Mangle(cc.Compiler.MangledPath, "Reset", []Type{I64})
	coldSolver := solveScriptTypes(t, ctx, cc, t.Name()+"Cold", "v = OuterReset(0)\nv")
	resetFunc := cc.Compiler.FuncCache[resetMangled]
	require.NotNil(t, resetFunc)
	require.True(t, resetFunc.Settled)
	coldVars := maps.Clone(resetFunc.Vars)

	warmSolver := solveScriptTypes(t, ctx, cc, t.Name()+"Warm", "v = OuterReset(0)\nv")
	require.Same(t, resetFunc, cc.Compiler.FuncCache[resetMangled])
	warmVars := maps.Clone(resetFunc.Vars)

	require.Equal(t, Array{ElemType: I64, Rank: 1}, coldVars["a"])
	require.Equal(t, Array{ElemType: I64, Rank: 1}, warmVars["a"])
	require.Equal(t, coldVars, warmVars, "a warm FuncCache must retain the specialization's variable types")
	require.Positive(t, coldSolver.TmpCounter)
	require.Zero(t, warmSolver.TmpCounter, "a settled closure must not be walked again by another script")
}

// Wide resolves one of 130 outputs per pass, exceeding the former limit.
func TestWideOutputClosureConverges(t *testing.T) {
	const outs = 130

	var b strings.Builder
	fmt.Fprintf(&b, "%s = Wide(k)\n", numberedNames("o", outs))
	fmt.Fprintf(&b, "    %s = Wide(k - 1)\n", numberedNames("p", outs))
	fmt.Fprintf(&b, "    \"-p%d\"\n", outs-1) // consume the tail slot; only o1..oN-1 read p
	b.WriteString("    o0 = 1\n")
	for i := 1; i < outs; i++ {
		fmt.Fprintf(&b, "    o%d = p%d + 1\n", i, i-1)
	}

	l := lexer.New("TestWideCode", b.String())
	cp := parser.NewCodeParser(l)
	code := cp.Parse()
	require.Empty(t, cp.Errors())

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "test", "", code)
	require.Empty(t, cc.Compile())

	sl := lexer.New("TestWideScript", fmt.Sprintf("%s = Wide(3)\nv0", numberedNames("v", outs)))
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Empty(t, ts.Errors)
	wide := cc.Compiler.FuncCache[Mangle(cc.Compiler.MangledPath, "Wide", []Type{I64})]
	require.NotNil(t, wide)
	require.True(t, wide.AllTypesInferred(), "every one of the %d output slots must resolve", outs)
}

// C's p becomes known only after resolving the C -> B backedge.
func TestNestedBackEdgeRebuildsBodyFacts(t *testing.T) {
	code := mustParseCode(t, `res = A(k)
    t = B(k)
    res = t + 1

res = B(k)
    u = C(k)
    res = u + 1

res = C(k)
    p = B(k)
    res = 1
    res = k > 0 p
`)

	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "nestedBackEdge", "", code)
	require.Empty(t, cc.Compile())

	sl := lexer.New("TestNestedBackEdgeScript", "v = A(2)\nv")
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()
	require.Empty(t, ts.Errors)

	for _, fn := range []struct {
		name  string
		local string
	}{{"A", "t"}, {"B", "u"}, {"C", "p"}} {
		mangled := Mangle(cc.Compiler.MangledPath, fn.name, []Type{I64})
		cached := sc.Compiler.FuncCache[mangled]
		require.NotNil(t, cached)
		require.True(t, cached.Settled)
		require.Contains(t, cached.Vars, fn.local,
			"%s's local %q must be typed by a sweep that reached it", fn.name, fn.local)
	}
}

func TestBrokenCalleeBlamedThroughWrapper(t *testing.T) {
	code := mustParseCode(t, `res = Root(k)
    res = AA(k)

res = AA(k)
    res = ZBrokenX(k)

res = ZBrokenX(k)
    res = ZBrokenX(k - 1)
`)
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "wrapperBlame", "", code)
	require.Empty(t, cc.Compile())

	sl := lexer.New("TestWrapperBlameScript", "v = Root(3)\nv")
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Len(t, ts.Errors, 1)
	require.Contains(t, ts.Errors[0].Msg, "Function ZBrokenX is not converging")
	require.Equal(t, 7, ts.Errors[0].Token.Line, "must point at ZBrokenX's own declaration")
}

// Array(Empty) and StrG outputs must widen on both cold and warm solves.
func TestOutputTypesRefineMonotonically(t *testing.T) {
	for _, tt := range []struct {
		name string
		seed string
		grow string
		want Type
	}{
		{"array", "[]0", "⊕ [1]", Array{ElemType: I64, Rank: 1}},
		{"string", `"lit"`, `⊕ "x"`, StrH{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code := mustParseCode(t, fmt.Sprintf(`res = Root(k)
    res = %s
    res = k > 0 Relay(k)

res = Relay(k)
    res = Root(k - 1) %s
`, tt.seed, tt.grow))

			ctx := llvm.NewContext()
			defer ctx.Dispose()
			cc := NewCodeCompiler(ctx, "outputRefine"+tt.name, "", code)
			require.Empty(t, cc.Compile())

			solveScriptTypes(t, ctx, cc, t.Name()+"Cold", "v = Root(3)\nv")
			coldBindings := make(map[string]Type)
			for _, name := range []string{"Root", "Relay"} {
				mangled := Mangle(cc.Compiler.MangledPath, name, []Type{I64})
				coldBindings[name] = cc.Compiler.FuncCache[mangled].Vars["res"]
			}

			solveScriptTypes(t, ctx, cc, t.Name()+"Warm", "v = Root(3)\nv")
			warmBindings := make(map[string]Type)
			for _, name := range []string{"Root", "Relay"} {
				mangled := Mangle(cc.Compiler.MangledPath, name, []Type{I64})
				cached := cc.Compiler.FuncCache[mangled]
				require.NotNil(t, cached)
				warmBindings[name] = cached.Vars["res"]
				require.True(t, TypeEqual(tt.want, cached.Sig.OutTypes[0]), "%s output: got %s, want %s", name, cached.Sig.OutTypes[0], tt.want)

				require.True(t, cached.Settled)
				require.True(t, TypeEqual(tt.want, coldBindings[name]), "%s cold output binding", name)
				require.True(t, TypeEqual(tt.want, warmBindings[name]), "%s warm output binding", name)
			}
		})
	}
}

// Consume precedes Root's StrH refinement and must be remangled on the stable sweep.
func TestRefinedOutputSeedsStableBody(t *testing.T) {
	code := mustParseCode(t, `res = Root(k)
    res = "lit"
    tmp = Consume(res)
    "-tmp"
    res = k > 0 Relay(k)

res = Relay(k)
    res = Root(k - 1) ⊕ "x"

res = Consume(x)
    res = x
`)
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "seedRefinedOutput", "", code)
	require.Empty(t, cc.Compile())

	sl := lexer.New("TestSeedRefinedOutputScript", "v = Root(3)\nv")
	sp := parser.NewScriptParser(sl)
	program := sp.Parse()
	require.Empty(t, sp.Errors())

	sc := NewScriptCompiler(ctx, t.Name(), program, cc)
	ts := NewTypeSolver(sc)
	ts.Solve()

	require.Empty(t, ts.Errors)
	heapConsumer := cc.Compiler.FuncCache[Mangle(cc.Compiler.MangledPath, "Consume", []Type{StrH{}})]
	require.NotNil(t, heapConsumer, "the stable body sweep must remangle Consume with Root's StrH output slot")
	require.True(t, heapConsumer.AllTypesInferred())

	root := code.Statements[0].(*ast.FuncStatement)
	consumeStmt := root.Body.Statements[1].(*ast.LetStatement)
	consumeCall := consumeStmt.Value[0].(*ast.CallExpression)
	rootMangled := Mangle(cc.Compiler.MangledPath, "Root", []Type{I64})
	callInfo := ts.ExprCache[key(rootMangled, consumeCall)]
	require.NotNil(t, callInfo)
	require.Len(t, callInfo.CallParamTypes, 1)
	require.Len(t, callInfo.ScalarCallParamTypes, 1)
	require.True(t, TypeEqual(StrH{}, callInfo.CallParamTypes[0]), "final call metadata must use the output slot's StrH storage type")
	require.True(t, TypeEqual(StrH{}, callInfo.ScalarCallParamTypes[0]), "final scalar-call metadata must use the output slot's StrH storage type")
}

func TestFunctionOutputTypedEmptyTableMatchesStorage(t *testing.T) {
	code := mustParseCode(t, `res = ResetTable(k)
    "-k"
    res = [
      : Name("") Score(0)
    ]
`)
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "tableOutputJoin", "", code)
	require.Empty(t, cc.Compile())

	sc := NewScriptCompiler(ctx, t.Name(), &ast.Program{}, cc)
	ts := NewTypeSolver(sc)
	concrete := Table{Columns: []TableColumn{
		{Name: "Name", ElemType: StrH{}},
		{Name: "Score", ElemType: I64},
	}}

	resetTemplate := code.Statements[0].(*ast.FuncStatement)
	resetMangled := Mangle(cc.Compiler.MangledPath, "ResetTable", []Type{I64})
	reset := &FuncInfo{
		Sig:  Func{Name: "ResetTable", Params: []Type{I64}, OutTypes: []Type{concrete}},
		Vars: make(map[string]Type),
	}
	cc.Compiler.FuncCache[resetMangled] = reset
	ts.Converging = false
	require.True(t, ts.TypeFunc(resetMangled, resetTemplate))
	require.Empty(t, ts.Errors)
	require.False(t, ts.Converging, "a typed empty table must not narrow or count as output progress")
	require.True(t, TypeEqual(concrete, reset.Sig.OutTypes[0]))
	require.True(t, TypeEqual(concrete, reset.Vars["res"]))
}

func TestUnsettledProvisionalIsRevisitedAcrossScripts(t *testing.T) {
	code := mustParseCode(t, `res = Outer(k)
    t = A(k)
    res = Leaf(t)
    res = k == 0 0

res = A(k)
    p = Outer(k)
    res = p + 1

res = Other(k)
    t = B(k)
    res = Leaf(t)
    res = k == 0 0.5

res = B(k)
    p = Other(k)
    res = p + 1.0

res = Leaf(x)
    res = x
`)
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	cc := NewCodeCompiler(ctx, "remangle", "", code)
	require.Empty(t, cc.Compile())

	solveScriptTypes(t, ctx, cc, t.Name()+"Outer", "v = Outer(0)\nv")
	integerLeaf := cc.Compiler.FuncCache[Mangle(cc.Compiler.MangledPath, "Leaf", []Type{I64})]
	require.NotNil(t, integerLeaf)
	require.True(t, integerLeaf.Settled)

	provisional := cc.Compiler.FuncCache[Mangle(cc.Compiler.MangledPath, "Leaf", []Type{Unresolved{}})]
	require.NotNil(t, provisional)
	require.False(t, provisional.Settled)
	provisional.Vars["sentinel"] = I64

	otherSolver := solveScriptTypes(t, ctx, cc, t.Name()+"Other", "v = Other(0)\nv")
	require.Same(t, provisional, cc.Compiler.FuncCache[Mangle(cc.Compiler.MangledPath, "Leaf", []Type{Unresolved{}})])
	require.False(t, provisional.Settled)
	require.NotContains(t, provisional.Vars, "sentinel", "the second script must rewalk the unsettled specialization")
	floatLeaf := cc.Compiler.FuncCache[Mangle(cc.Compiler.MangledPath, "Leaf", []Type{F64})]
	require.NotNil(t, floatLeaf)
	require.True(t, floatLeaf.Settled)

	other := code.Statements[2].(*ast.FuncStatement)
	leafCall := other.Body.Statements[1].(*ast.LetStatement).Value[0].(*ast.CallExpression)
	otherMangled := Mangle(cc.Compiler.MangledPath, "Other", []Type{I64})
	callInfo := otherSolver.ExprCache[key(otherMangled, leafCall)]
	require.NotNil(t, callInfo)
	require.Equal(t, []Type{F64}, callInfo.CallParamTypes)
	require.Equal(t, []Type{F64}, callInfo.ScalarCallParamTypes)
}
