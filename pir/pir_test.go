package pir

import (
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/token"
)

type testType string

func (t testType) String() string { return string(t) }

type unknownNode OutcomeID

func (unknownNode) node() {}

// sameSpelling stands in for the compiler's binding-compatibility relation;
// these tests exercise the plan invariants, not the type system.
// sameSpelling stands in for the compiler's binding relation, which takes only
// types a binding can have and panics on a NoValue.
func sameSpelling(target, outcome Type) bool {
	if target == (NoValue{}) || outcome == (NoValue{}) {
		panic("internal: a slot with no value is no binding type")
	}
	return target.String() == outcome.String()
}

func intLit(value int64) ast.Expression {
	lit := strconv.FormatInt(value, 10)
	return &ast.IntegerLiteral{Token: token.Token{Type: token.INT, Literal: lit}, Value: value}
}

func floatLit(value float64) ast.Expression {
	lit := strconv.FormatFloat(value, 'f', 1, 64)
	return &ast.FloatLiteral{Token: token.Token{Type: token.FLOAT, Literal: lit}, Value: value}
}

func ident(name string) ast.Expression {
	return &ast.Identifier{Token: token.Token{Type: token.IDENT, Literal: name}, Value: name}
}

func strLit(text string) ast.Expression {
	return &ast.StringLiteral{Token: token.Token{Type: token.STRING, Literal: text}}
}

func call(name string, args ...ast.Expression) ast.Expression {
	return &ast.CallExpression{Token: token.Token{Type: token.LPAREN, Literal: "("}, Function: ident(name).(*ast.Identifier), Arguments: args}
}

func concat(left, right ast.Expression) ast.Expression {
	return &ast.InfixExpression{Token: token.Token{Type: token.OPERATOR, Literal: "⊕"}, Left: left, Operator: "⊕", Right: right}
}

func greater(left, right ast.Expression) *ast.InfixExpression {
	return &ast.InfixExpression{Token: token.Token{Type: token.GTR, Literal: ">"}, Left: left, Operator: ">", Right: right}
}

func plus(left, right ast.Expression) ast.Expression {
	return &ast.InfixExpression{Token: token.Token{Type: token.OPERATOR, Literal: "+"}, Left: left, Operator: "+", Right: right}
}

func divide(left, right ast.Expression) ast.Expression {
	return &ast.InfixExpression{Token: token.Token{Type: token.OPERATOR, Literal: "÷"}, Left: left, Operator: "÷", Right: right}
}

func logicalOr(left, right ast.Expression) *ast.InfixExpression {
	return &ast.InfixExpression{Token: token.Token{Type: token.OPERATOR, Literal: token.SYM_COND_OR}, Left: left, Operator: token.SYM_COND_OR, Right: right}
}

func logicalAnd(left, right ast.Expression) *ast.InfixExpression {
	return &ast.InfixExpression{Token: token.Token{Type: token.OPERATOR, Literal: token.SYM_COND_AND}, Left: left, Operator: token.SYM_COND_AND, Right: right}
}

// read is `arr[index]`, a checked access.
func read(arr string, index int64) ast.Expression {
	return &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident(arr), Range: intLit(index)}
}

func unmanagedSlot(t Type) Slot { return Slot{Type: t} }
func ownedSlot(t Type) Slot     { return Slot{Type: t, Ownership: Owned} }
func borrowedSlot(t Type, owner string) Slot {
	return Slot{Type: t, Ownership: Borrowed, Owner: owner, Whole: true}
}
func elementSlot(t Type, owner string) Slot { return Slot{Type: t, Ownership: Borrowed, Owner: owner} }

func local(name string, t Type) Target { return Target{Kind: LocalTarget, Name: name, Type: t} }

// heapLocal is an existing owning binding holding a heap value.
func heapLocal(name string, t Type) Target {
	return Target{Kind: LocalTarget, Name: name, Type: t, TypeOwnsHeap: true, HoldsHeap: true}
}

// widenedLocal is an existing binding declared non-owning that nevertheless
// holds a heap value a previous transfer left in it.
func widenedLocal(name string, t Type) Target {
	return Target{Kind: LocalTarget, Name: name, Type: t, HoldsHeap: true}
}

// heapOutput is a function output of an owning type, holding its slot's seed
// or an earlier write.
func heapOutput(name string, t Type) Target {
	return Target{Kind: OutputTarget, Name: name, Type: t, TypeOwnsHeap: true, HoldsHeap: true}
}

// joinPlan is `res = a ⊕ b` in the body of Join, before elaboration.
func joinPlan() *AssignPlan {
	str := testType("Str")
	return &AssignPlan{
		Head:    Head{Label: "assign res", Func: "Str = Join(Str, Str)", Source: "res = a ⊕ b"},
		Execute: []Node{&Eval{Result: 0, Expr: concat(ident("a"), ident("b")), Slots: []Slot{ownedSlot(str)}}},
		Commit:  []Mapping{{Target: heapOutput("res", str), Outcome: OutcomeRef{Outcome: 0}}},
	}
}

// printPlan is `"x: -x", s, Pair(n)` at the script root: a literal, a
// borrowed read, and a call that yields an unmanaged slot and an owned one.
func printPlan() *PrintPlan {
	i64, str := testType("I64"), testType("Str")
	return &PrintPlan{
		Head: Head{Label: "print", Source: `"x: -x", s, Pair(n)`},
		Evals: []*Eval{
			{Result: 0, Expr: ident("s"), Slots: []Slot{borrowedSlot(str, "s")}},
			{Result: 1, Expr: call("Pair", ident("n")), Slots: []Slot{unmanagedSlot(i64), ownedSlot(str)}},
		},
		Args: []PrintArg{{Literal: strLit("x: -x").(*ast.StringLiteral)}, {Outcome: 0}, {Outcome: 1}},
	}
}

func swapPlan() *AssignPlan {
	return &AssignPlan{
		Head: Head{Label: "assign a, b", Source: "a, b = b, a"},
		Execute: []Node{
			&Eval{Result: 0, Expr: ident("b"), Slots: []Slot{unmanagedSlot(testType("I64"))}},
			&Eval{Result: 1, Expr: ident("a"), Slots: []Slot{unmanagedSlot(testType("I64"))}},
		},
		Commit: []Mapping{
			{Target: local("a", testType("I64")), Outcome: OutcomeRef{Outcome: 0}},
			{Target: local("b", testType("I64")), Outcome: OutcomeRef{Outcome: 1}},
		},
	}
}

// heapSwapPlan is `a, b = b, a` over heap strings, before elaboration.
func heapSwapPlan() *AssignPlan {
	str := testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign a, b", Source: "a, b = b, a"},
		Execute: []Node{
			&Eval{Result: 0, Expr: ident("b"), Slots: []Slot{borrowedSlot(str, "b")}},
			&Eval{Result: 1, Expr: ident("a"), Slots: []Slot{borrowedSlot(str, "a")}},
		},
		Commit: []Mapping{
			{Target: heapLocal("a", str), Outcome: OutcomeRef{Outcome: 0}},
			{Target: heapLocal("b", str), Outcome: OutcomeRef{Outcome: 1}},
		},
	}
}

// replacePlan is `x, _ = x ⊕ "!", "a" ⊕ "b"`: x's old value is replaced by an
// owned outcome, and a second owned outcome is discarded.
func replacePlan() *AssignPlan {
	str := testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign x, _", Source: `x, _ = x ⊕ "!", "a" ⊕ "b"`},
		Execute: []Node{
			&Eval{Result: 0, Expr: concat(ident("x"), strLit("!")), Slots: []Slot{ownedSlot(str)}},
			&Eval{Result: 1, Expr: concat(strLit("a"), strLit("b")), Slots: []Slot{ownedSlot(str)}},
		},
		Commit: []Mapping{
			{Target: heapLocal("x", str), Outcome: OutcomeRef{Outcome: 0}},
			{Target: Target{Kind: DiscardTarget}, Outcome: OutcomeRef{Outcome: 1}},
		},
	}
}

// skipPlan is `kept, fresh, _ = sarr[9], sarr[0], sarr[1]` over heap strings,
// before elaboration: each read may skip, into a binding that holds a value,
// a fresh binding, and a discard.
func skipPlan() *AssignPlan {
	str := testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign kept, fresh, _", Source: "kept, fresh, _ = sarr[9], sarr[0], sarr[1]"},
		Execute: []Node{
			&Eval{Result: 0, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true},
			&Eval{Result: 1, Expr: read("sarr", 0), Slots: []Slot{ownedSlot(str)}, Checked: true},
			&Eval{Result: 2, Expr: read("sarr", 1), Slots: []Slot{ownedSlot(str)}, Checked: true},
		},
		Commit: []Mapping{
			{Target: heapLocal("kept", str), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip},
			{Target: Target{Kind: LocalTarget, Name: "fresh", Type: str, TypeOwnsHeap: true, Fresh: true}, Outcome: OutcomeRef{Outcome: 1}, OnSkip: ZeroOnSkip},
			{Target: Target{Kind: DiscardTarget}, Outcome: OutcomeRef{Outcome: 2}},
		},
	}
}

// firstPlan is `s = sarr[9] || h` over heap strings, before elaboration: an
// owned read that falls back to a borrow.
func firstPlan() *AssignPlan {
	str := testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: "s = sarr[9] || h"},
		Execute: []Node{&First{Result: 0, Types: []Type{str}, Sides: [][]Node{
			{&Eval{Result: 1, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true}},
			{&Eval{Result: 2, Expr: ident("h"), Slots: []Slot{borrowedSlot(str, "h")}}},
		}}},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}}},
	}
}

// chainPlan is `n, z, m = 5, sarr[9] || sarr[8] || sarr[7], 7`, before
// elaboration: a first between two evals, whose last side may skip too, into
// a fresh binding.
func chainPlan() *AssignPlan {
	i64, str := testType("I64"), testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign n, z, m", Source: "n, z, m = 5, sarr[9] || sarr[8] || sarr[7], 7"},
		Execute: []Node{
			&Eval{Result: 0, Expr: intLit(5), Slots: []Slot{unmanagedSlot(i64)}},
			&First{Result: 1, Types: []Type{str}, Sides: [][]Node{
				{&Eval{Result: 2, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true}},
				{&Eval{Result: 3, Expr: read("sarr", 8), Slots: []Slot{ownedSlot(str)}, Checked: true}},
				{&Eval{Result: 4, Expr: read("sarr", 7), Slots: []Slot{ownedSlot(str)}, Checked: true}},
			}},
			&Eval{Result: 5, Expr: intLit(7), Slots: []Slot{unmanagedSlot(i64)}},
		},
		Commit: []Mapping{
			{Target: local("n", i64), Outcome: OutcomeRef{Outcome: 0}},
			{Target: Target{Kind: LocalTarget, Name: "z", Type: str, TypeOwnsHeap: true, Fresh: true}, Outcome: OutcomeRef{Outcome: 1}, OnSkip: ZeroOnSkip},
			{Target: local("m", i64), Outcome: OutcomeRef{Outcome: 5}},
		},
	}
}

// firstCheckPlan is `s = sarr[9] > "a" || h` over heap strings, before
// elaboration: the checked read splits out before its check, which takes its
// ownership and falls back on comparison failure.
func firstCheckPlan() *AssignPlan {
	str := testType("Str")
	r9 := read("sarr", 9)
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = sarr[9] > "a" || h`},
		Execute: []Node{&First{Result: 0, Types: []Type{str}, Sides: [][]Node{
			{
				&Eval{Result: 1, Expr: r9, Slots: []Slot{ownedSlot(str)}, Checked: true},
				&Check{Result: 2, Expr: greater(r9, strLit("a")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: r9, Outcome: 1}}},
			},
			{&Eval{Result: 3, Expr: ident("h"), Slots: []Slot{borrowedSlot(str, "h")}}},
		}}},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}}},
	}
}

// firstLastPlan is `t = MkStr(a) > "a" && MkStr(b) || h` over heap strings,
// before elaboration: a side that is an && of its own, which binds no
// outcome, its final side supplying the value where its check held.
func firstLastPlan() *AssignPlan {
	str := testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign t", Source: `t = MkStr(a) > "a" && MkStr(b) || h`},
		Execute: []Node{&First{Result: 0, Types: []Type{str}, Sides: [][]Node{
			{&Last{Result: NoOutcome, Types: []Type{str}, Sides: [][]Node{
				{&Check{Result: 1, Expr: greater(call("MkStr", ident("a")), strLit("a")), Slots: []Slot{ownedSlot(str)}}},
				{&Eval{Result: 2, Expr: call("MkStr", ident("b")), Slots: []Slot{ownedSlot(str)}}},
			}}},
			{&Eval{Result: 3, Expr: ident("h"), Slots: []Slot{borrowedSlot(str, "h")}}},
		}}},
		Commit: []Mapping{{Target: heapLocal("t", str), Outcome: OutcomeRef{Outcome: 0}}},
	}
}

// firstLastsPlan is `s = sarr[9] > "a" && sarr[8] || sarr[7] > "b" && sarr[6]`
// over heap strings, before elaboration: each side is an && of its own whose
// check and final side both read, and only the first has a fallback after it.
func firstLastsPlan() *AssignPlan {
	str := testType("Str")
	r9, r7 := read("sarr", 9), read("sarr", 7)
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = sarr[9] > "a" && sarr[8] || sarr[7] > "b" && sarr[6]`},
		Execute: []Node{&First{Result: 0, Types: []Type{str}, Sides: [][]Node{
			{&Last{Result: NoOutcome, Types: []Type{str}, Sides: [][]Node{
				{
					&Eval{Result: 1, Expr: r9, Slots: []Slot{ownedSlot(str)}, Checked: true},
					&Check{Result: 2, Expr: greater(r9, strLit("a")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: r9, Outcome: 1}}},
				},
				{&Eval{Result: 3, Expr: read("sarr", 8), Slots: []Slot{ownedSlot(str)}, Checked: true}},
			}}},
			{&Last{Result: NoOutcome, Types: []Type{str}, Sides: [][]Node{
				{
					&Eval{Result: 4, Expr: r7, Slots: []Slot{ownedSlot(str)}, Checked: true},
					&Check{Result: 5, Expr: greater(r7, strLit("b")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: r7, Outcome: 4}}},
				},
				{&Eval{Result: 6, Expr: read("sarr", 6), Slots: []Slot{ownedSlot(str)}, Checked: true}},
			}}},
		}}},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip}},
	}
}

// gatePlan is `s = sarr[1] > "m" sarr[9]` over heap strings, before
// elaboration: the check's read splits out before it and is taken by the check
// that the gate only tests; the gate's region reads another into a binding.
func gatePlan() *AssignPlan {
	str := testType("Str")
	r1 := read("sarr", 1)
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = sarr[1] > "m" sarr[9]`},
		Execute: []Node{
			&Eval{Result: 0, Expr: r1, Slots: []Slot{ownedSlot(str)}, Checked: true},
			&Check{Result: 1, Expr: greater(r1, strLit("m")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: r1, Outcome: 0}}},
			&Gate{Cond: 1, Body: []Node{
				&Eval{Result: 2, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true},
			}},
		},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 2}, OnSkip: KeepOnSkip}},
	}
}

// lastGatePlan is `s = sarr[1] > "m" && t > "a" u` over heap strings, before
// elaboration: the gate takes a last of two checks, the first of which splits
// out its read, and the region reads a binding.
func lastGatePlan() *AssignPlan {
	str := testType("Str")
	r1 := read("sarr", 1)
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = sarr[1] > "m" && t > "a" u`},
		Execute: []Node{
			&Last{Result: 0, Types: []Type{NoValue{}}, Sides: [][]Node{
				{
					&Eval{Result: 1, Expr: r1, Slots: []Slot{ownedSlot(str)}, Checked: true},
					&Check{Result: 2, Expr: greater(r1, strLit("m")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: r1, Outcome: 1}}},
				},
				{&Check{Result: 3, Expr: greater(ident("t"), strLit("a")), Slots: []Slot{borrowedSlot(str, "t")}}},
			}},
			&Gate{Cond: 0, Body: []Node{
				&Eval{Result: 4, Expr: ident("u"), Slots: []Slot{borrowedSlot(str, "u")}},
			}},
		},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 4}, OnSkip: KeepOnSkip}},
	}
}

// lastValuePlan is `s = sarr[1] > "m" && sarr[9]` over heap strings, before
// elaboration: the check splits out its read and only tests it, and the final
// side reads the copy the binding takes.
func lastValuePlan() *AssignPlan {
	str := testType("Str")
	r1 := read("sarr", 1)
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = sarr[1] > "m" && sarr[9]`},
		Execute: []Node{
			&Last{Result: 0, Types: []Type{str}, Sides: [][]Node{
				{
					&Eval{Result: 1, Expr: r1, Slots: []Slot{ownedSlot(str)}, Checked: true},
					&Check{Result: 2, Expr: greater(r1, strLit("m")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: r1, Outcome: 1}}},
				},
				{&Eval{Result: 3, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true}},
			}},
		},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip}},
	}
}

// readGatePlan is `s = sarr[9] u` over heap strings, before elaboration: the
// gate takes a read it only tests, which yields where its index is in bounds.
func readGatePlan() *AssignPlan {
	str := testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = sarr[9] u`},
		Execute: []Node{
			&Eval{Result: 0, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true},
			&Gate{Cond: 0, Body: []Node{
				&Eval{Result: 1, Expr: ident("u"), Slots: []Slot{borrowedSlot(str, "u")}},
			}},
		},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 1}, OnSkip: KeepOnSkip}},
	}
}

// testedReadPlan is `x = sarr[9] && 7`, before elaboration: a last of an
// integer whose side before the final one reads a string it only tests.
func testedReadPlan() *AssignPlan {
	i64, str := testType("I64"), testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign x", Source: `x = sarr[9] && 7`},
		Execute: []Node{&Last{Result: 0, Types: []Type{i64}, Sides: [][]Node{
			{&Eval{Result: 1, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true}},
			{&Eval{Result: 2, Expr: intLit(7), Slots: []Slot{unmanagedSlot(i64)}}},
		}}},
		Commit: []Mapping{{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip}},
	}
}

// checkPlan is `s = MkStr(n) > "a"` over heap strings, before elaboration: the
// binding takes the string the check built, where the comparison holds.
func checkPlan() *AssignPlan {
	str := testType("Str")
	return &AssignPlan{
		Head:    Head{Label: "assign s", Source: `s = MkStr(n) > "a"`},
		Execute: []Node{&Check{Result: 0, Expr: greater(call("MkStr", ident("n")), strLit("a")), Slots: []Slot{ownedSlot(str)}}},
		Commit:  []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip}},
	}
}

// firstGatePlan is `s = sarr[9] > "a" || t > "b" u` over heap strings, before
// elaboration: the gate takes a first of two checks, the first of which splits
// out its read, and the region reads a binding.
func firstGatePlan() *AssignPlan {
	str := testType("Str")
	r9 := read("sarr", 9)
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = sarr[9] > "a" || t > "b" u`},
		Execute: []Node{
			&First{Result: 0, Types: []Type{NoValue{}}, Sides: [][]Node{
				{
					&Eval{Result: 1, Expr: r9, Slots: []Slot{ownedSlot(str)}, Checked: true},
					&Check{Result: 2, Expr: greater(r9, strLit("a")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: r9, Outcome: 1}}},
				},
				{&Check{Result: 3, Expr: greater(ident("t"), strLit("b")), Slots: []Slot{borrowedSlot(str, "t")}}},
			}},
			&Gate{Cond: 0, Body: []Node{
				&Eval{Result: 4, Expr: ident("u"), Slots: []Slot{borrowedSlot(str, "u")}},
			}},
		},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 4}, OnSkip: KeepOnSkip}},
	}
}

// testedFirstPlan is `x = (sarr[9] || MkStr(b) > "a") && 7`, before
// elaboration: a first with no value that a last of an integer only tests,
// its own sides an eval and a check of strings.
func testedFirstPlan() *AssignPlan {
	i64, str := testType("I64"), testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign x", Source: `x = (sarr[9] || MkStr(b) > "a") && 7`},
		Execute: []Node{&Last{Result: 0, Types: []Type{i64}, Sides: [][]Node{
			{&First{Result: NoOutcome, Types: []Type{NoValue{}}, Sides: [][]Node{
				{&Eval{Result: 1, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true}},
				{&Check{Result: 2, Expr: greater(call("MkStr", ident("b")), strLit("a")), Slots: []Slot{ownedSlot(str)}}},
			}}},
			{&Eval{Result: 3, Expr: intLit(7), Slots: []Slot{unmanagedSlot(i64)}}},
		}}},
		Commit: []Mapping{{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip}},
	}
}

// nestedFirstPlan is `s = n > 0 && (sarr[9] > "a" || sarr[8] > "b") || h` over
// heap strings, before elaboration: a first in a last in a first, the inner
// one the last's final side, so three nodes can supply the value.
func nestedFirstPlan() *AssignPlan {
	i64, str := testType("I64"), testType("Str")
	r9, r8 := read("sarr", 9), read("sarr", 8)
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = n > 0 && (sarr[9] > "a" || sarr[8] > "b") || h`},
		Execute: []Node{&First{Result: 0, Types: []Type{str}, Sides: [][]Node{
			{&Last{Result: NoOutcome, Types: []Type{str}, Sides: [][]Node{
				{&Check{Result: 1, Expr: greater(ident("n"), intLit(0)), Slots: []Slot{unmanagedSlot(i64)}}},
				{&First{Result: NoOutcome, Types: []Type{str}, Sides: [][]Node{
					{
						&Eval{Result: 2, Expr: r9, Slots: []Slot{ownedSlot(str)}, Checked: true},
						&Check{Result: 3, Expr: greater(r9, strLit("a")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: r9, Outcome: 2}}},
					},
					{
						&Eval{Result: 4, Expr: r8, Slots: []Slot{ownedSlot(str)}, Checked: true},
						&Check{Result: 5, Expr: greater(r8, strLit("b")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: r8, Outcome: 4}}},
					},
				}}},
			}}},
			{&Eval{Result: 6, Expr: ident("h"), Slots: []Slot{borrowedSlot(str, "h")}}},
		}}},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}}},
	}
}

// finalFirstPlan is `s = n > 0 && (sarr[9] > "a" || sarr[8] > "b")` over heap
// strings, before elaboration: a value last whose final side is a first, with
// no fallback after the last itself.
func finalFirstPlan() *AssignPlan {
	p := nestedFirstPlan()
	last := sideLastAt(p, 0, 0)
	last.Result = 0
	p.Head.Source = `s = n > 0 && (sarr[9] > "a" || sarr[8] > "b")`
	p.Execute = []Node{last}
	p.Commit[0].OnSkip = KeepOnSkip
	return p
}

// i64Slots lists the slots of an unmanaged I64 node of n slots.
func i64Slots(n int) []Slot {
	slots := make([]Slot, n)
	for i := range slots {
		slots[i] = unmanagedSlot(testType("I64"))
	}
	return slots
}

// tuple is a call of name over integer literals, which returns one slot per
// argument.
func tuple(name string, values ...int64) ast.Expression {
	args := make([]ast.Expression, len(values))
	for i, v := range values {
		args[i] = intLit(v)
	}
	return call(name, args...)
}

// alignFirstPlan is `x, y = Pair(1, 2) > Pair(0, 5) || G(7)`, before
// elaboration: a first of two slots whose second side, of one, an align
// repeats.
func alignFirstPlan() *AssignPlan {
	i64 := testType("I64")
	return &AssignPlan{
		Head: Head{Label: "assign x, y", Source: "x, y = Pair(1, 2) > Pair(0, 5) || G(7)"},
		Execute: []Node{&First{Result: 0, Types: []Type{i64, i64}, Sides: [][]Node{
			{&Check{Result: 1, Expr: greater(tuple("Pair", 1, 2), tuple("Pair", 0, 5)), Slots: i64Slots(2)}},
			{&Eval{Result: 2, Expr: call("G", intLit(7)), Slots: i64Slots(1)}, &Align{Result: 3, Types: []Type{i64, i64}, Source: 2}},
		}}},
		Commit: []Mapping{
			{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 0, Slot: 0}},
			{Target: local("y", i64), Outcome: OutcomeRef{Outcome: 0, Slot: 1}},
		},
	}
}

// alignLastPlan is `x, y = Pair(5, 7) > Pair(9, 2) && 9`, before elaboration:
// a last of two slots whose final side, of one, an align repeats.
func alignLastPlan() *AssignPlan {
	i64 := testType("I64")
	return &AssignPlan{
		Head: Head{Label: "assign x, y", Source: "x, y = Pair(5, 7) > Pair(9, 2) && 9"},
		Execute: []Node{&Last{Result: 0, Types: []Type{i64, i64}, Sides: [][]Node{
			{&Check{Result: 1, Expr: greater(tuple("Pair", 5, 7), tuple("Pair", 9, 2)), Slots: i64Slots(2)}},
			{&Eval{Result: 2, Expr: intLit(9), Slots: i64Slots(1)}, &Align{Result: 3, Types: []Type{i64, i64}, Source: 2}},
		}}},
		Commit: []Mapping{
			{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 0, Slot: 0}, OnSkip: KeepOnSkip},
			{Target: local("y", i64), Outcome: OutcomeRef{Outcome: 0, Slot: 1}, OnSkip: KeepOnSkip},
		},
	}
}

// alignedFirstPlan is `x, y = Pair(1, 2) > Pair(5, 0) && (1 > 2 || G(7))`,
// before elaboration: the final side of a last of two slots is a first of
// one, which binds an outcome because the align that repeats it names it.
func alignedFirstPlan() *AssignPlan {
	i64 := testType("I64")
	p := alignLastPlan()
	p.Head.Source = "x, y = Pair(1, 2) > Pair(5, 0) && (1 > 2 || G(7))"
	lastAt(p, 0).Sides[0][0].(*Check).Expr = greater(tuple("Pair", 1, 2), tuple("Pair", 5, 0))
	lastAt(p, 0).Sides[1] = []Node{
		&First{Result: 2, Types: []Type{i64}, Sides: [][]Node{
			{&Check{Result: 3, Expr: greater(intLit(1), intLit(2)), Slots: i64Slots(1)}},
			{&Eval{Result: 4, Expr: call("G", intLit(7)), Slots: i64Slots(1)}},
		}},
		&Align{Result: 5, Types: []Type{i64, i64}, Source: 2},
	}
	return p
}

// gateListPlan is `h = Pair(1, 2) > Pair(0, 1) && Triple(1, 2, 3) >
// Triple(0, 5, 2) 7`, before elaboration: the last a gate takes, whose side
// of two slots before its next ends with an all.
func gateListPlan() *AssignPlan {
	i64 := testType("I64")
	return &AssignPlan{
		Head: Head{Label: "assign h", Source: "h = Pair(1, 2) > Pair(0, 1) && Triple(1, 2, 3) > Triple(0, 5, 2) 7"},
		Execute: []Node{
			&Last{Result: 0, Types: []Type{NoValue{}, NoValue{}, NoValue{}}, Sides: [][]Node{
				{&Check{Result: 1, Expr: greater(tuple("Pair", 1, 2), tuple("Pair", 0, 1)), Slots: i64Slots(2)}, &All{Result: 2, Source: 1}},
				{&Check{Result: 3, Expr: greater(tuple("Triple", 1, 2, 3), tuple("Triple", 0, 5, 2)), Slots: i64Slots(3)}},
			}},
			&Gate{Cond: 0, Body: []Node{&Eval{Result: 4, Expr: intLit(7), Slots: i64Slots(1)}}},
		},
		Commit: []Mapping{{Target: local("h", i64), Outcome: OutcomeRef{Outcome: 4}, OnSkip: KeepOnSkip}},
	}
}

// unneededPlan is `hoA, hoB = PairStr(3, 1) > PairStr(1, 5) || PairStr(9,
// 9)`, before elaboration: the fallback's call builds both strings for the
// slots the check left empty, so it can build one no slot needs.
func unneededPlan() *AssignPlan {
	str := testType("Str")
	fresh := Target{Kind: LocalTarget, Type: str, TypeOwnsHeap: true, Fresh: true}
	hoA, hoB := fresh, fresh
	hoA.Name, hoB.Name = "hoA", "hoB"
	return &AssignPlan{
		Head: Head{Label: "assign hoA, hoB", Source: "hoA, hoB = PairStr(3, 1) > PairStr(1, 5) || PairStr(9, 9)"},
		Execute: []Node{&First{Result: 0, Types: []Type{str, str}, Sides: [][]Node{
			{&Check{Result: 1, Expr: greater(tuple("PairStr", 3, 1), tuple("PairStr", 1, 5)), Slots: []Slot{ownedSlot(str), ownedSlot(str)}}},
			{&Eval{Result: 2, Expr: tuple("PairStr", 9, 9), Slots: []Slot{ownedSlot(str), ownedSlot(str)}}},
		}}},
		Commit: []Mapping{
			{Target: hoA, Outcome: OutcomeRef{Outcome: 0, Slot: 0}},
			{Target: hoB, Outcome: OutcomeRef{Outcome: 0, Slot: 1}},
		},
	}
}

// storeBesideCopyPlan is `x, y = Pair(5, 7) > Pair(9, 2) && ("q" > "z" ||
// s)` into bindings declared non-owning, before elaboration: the first an
// align repeats stores its literal and copies the heap string s holds.
func storeBesideCopyPlan() *AssignPlan {
	str := testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign x, y", Source: `x, y = Pair(5, 7) > Pair(9, 2) && ("q" > "z" || s)`},
		Execute: []Node{&Last{Result: 0, Types: []Type{str, str}, Sides: [][]Node{
			{&Check{Result: 1, Expr: greater(tuple("Pair", 5, 7), tuple("Pair", 9, 2)), Slots: i64Slots(2)}},
			{&First{Result: 2, Types: []Type{str}, Sides: [][]Node{
				{&Check{Result: 3, Expr: greater(strLit("q"), strLit("z")), Slots: []Slot{unmanagedSlot(str)}}},
				{&Eval{Result: 4, Expr: ident("s"), Slots: []Slot{borrowedSlot(str, "s")}}},
			}}, &Align{Result: 5, Types: []Type{str, str}, Source: 2}},
		}}},
		Commit: []Mapping{
			{Target: local("x", str), Outcome: OutcomeRef{Outcome: 0, Slot: 0}, OnSkip: KeepOnSkip},
			{Target: local("y", str), Outcome: OutcomeRef{Outcome: 0, Slot: 1}, OnSkip: KeepOnSkip},
		},
	}
}

// storeBesideMovePlan is `x, y = "q" > "z" || PairStr(3, 1)` into bindings
// declared non-owning, before elaboration: the check an align repeats stores
// its literal, and the fallback moves the heap strings its call builds.
func storeBesideMovePlan() *AssignPlan {
	str := testType("Str")
	return &AssignPlan{
		Head: Head{Label: "assign x, y", Source: `x, y = "q" > "z" || PairStr(3, 1)`},
		Execute: []Node{&First{Result: 0, Types: []Type{str, str}, Sides: [][]Node{
			{&Check{Result: 1, Expr: greater(strLit("q"), strLit("z")), Slots: []Slot{unmanagedSlot(str)}}, &Align{Result: 2, Types: []Type{str, str}, Source: 1}},
			{&Eval{Result: 3, Expr: tuple("PairStr", 3, 1), Slots: []Slot{ownedSlot(str), ownedSlot(str)}}},
		}}},
		Commit: []Mapping{
			{Target: local("x", str), Outcome: OutcomeRef{Outcome: 0, Slot: 0}},
			{Target: local("y", str), Outcome: OutcomeRef{Outcome: 0, Slot: 1}},
		},
	}
}

// ownedAlignPlan is `targets = Pair(5, 7) > Pair(9, 2) && MkStr(7)` over heap
// strings, before elaboration: an align repeats one owned string, which first
// and second, mapping its two slots, would each consume.
func ownedAlignPlan(targets string, first, second Mapping) *AssignPlan {
	str := testType("Str")
	first.Outcome = OutcomeRef{Outcome: 0, Slot: 0}
	second.Outcome = OutcomeRef{Outcome: 0, Slot: 1}
	return &AssignPlan{
		Head: Head{Label: "assign " + targets, Source: targets + " = Pair(5, 7) > Pair(9, 2) && MkStr(7)"},
		Execute: []Node{&Last{Result: 0, Types: []Type{str, str}, Sides: [][]Node{
			{&Check{Result: 1, Expr: greater(tuple("Pair", 5, 7), tuple("Pair", 9, 2)), Slots: i64Slots(2)}},
			{&Eval{Result: 2, Expr: call("MkStr", intLit(7)), Slots: []Slot{ownedSlot(str)}}, &Align{Result: 3, Types: []Type{str, str}, Source: 2}},
		}}},
		Commit: []Mapping{first, second},
	}
}

// discardedUnneededPlan is `hoA, _ = PairStr(3, 1) > PairStr(1, 5) ||
// PairStr(9, 9)`, before elaboration: unneededPlan with its second slot
// discarded.
func discardedUnneededPlan() *AssignPlan {
	p := unneededPlan()
	p.Head = Head{Label: "assign hoA, _", Source: "hoA, _ = PairStr(3, 1) > PairStr(1, 5) || PairStr(9, 9)"}
	p.Commit[1].Target = Target{Kind: DiscardTarget}
	return p
}

// discardedFirstPlan is `_, _ = PairStr(3, 1) > PairStr(1, 5) || PairStr(9,
// 9)`, before elaboration: both sides build both slots, and both are discarded.
func discardedFirstPlan() *AssignPlan {
	p := unneededPlan()
	p.Head = Head{Label: "assign _, _", Source: "_, _ = PairStr(3, 1) > PairStr(1, 5) || PairStr(9, 9)"}
	p.Commit[0].Target = Target{Kind: DiscardTarget}
	p.Commit[1].Target = Target{Kind: DiscardTarget}
	return p
}

// checkSelectionPlan is `r, s = Pair(1, 2) > Pair(0, 5) && ((Pair(1, 2) >
// Pair(0, 5) || G(7)) > 0)`, before elaboration: the last's final side holds
// its check's selection, a first, then the check.
func checkSelectionPlan() *AssignPlan {
	i64 := testType("I64")
	or := logicalOr(greater(tuple("Pair", 1, 2), tuple("Pair", 0, 5)), call("G", intLit(7)))
	return &AssignPlan{
		Head: Head{Label: "assign r, s", Source: "r, s = Pair(1, 2) > Pair(0, 5) && ((Pair(1, 2) > Pair(0, 5) || G(7)) > 0)"},
		Execute: []Node{&Last{Result: 0, Types: []Type{i64, i64}, Sides: [][]Node{
			{&Check{Result: 1, Expr: greater(tuple("Pair", 1, 2), tuple("Pair", 0, 5)), Slots: i64Slots(2)}},
			{
				&First{Result: 2, Types: []Type{i64, i64}, Sides: [][]Node{
					{&Check{Result: 3, Expr: or.Left.(*ast.InfixExpression), Slots: i64Slots(2)}},
					{&Eval{Result: 4, Expr: or.Right, Slots: i64Slots(1)}, &Align{Result: 5, Types: []Type{i64, i64}, Source: 4}},
				}},
				&Check{Result: 6, Expr: greater(or, intLit(0)), Slots: i64Slots(2), Selections: []SelectionRef{{Expr: or, Outcome: 2}}},
			},
		}}},
		Commit: []Mapping{
			{Target: local("r", i64), Outcome: OutcomeRef{Outcome: 0, Slot: 0}, OnSkip: KeepOnSkip},
			{Target: local("s", i64), Outcome: OutcomeRef{Outcome: 0, Slot: 1}, OnSkip: KeepOnSkip},
		},
	}
}

// checkSelectionGatePlan is `g = (a > 9 || 4) > 3 7`, before elaboration: the
// gate takes a check whose selection is the first before it.
func checkSelectionGatePlan() *AssignPlan {
	i64 := testType("I64")
	or := logicalOr(greater(ident("a"), intLit(9)), intLit(4))
	return &AssignPlan{
		Head: Head{Label: "assign g", Source: "g = (a > 9 || 4) > 3 7"},
		Execute: []Node{
			&First{Result: 0, Types: []Type{i64}, Sides: [][]Node{
				{&Check{Result: 1, Expr: or.Left.(*ast.InfixExpression), Slots: i64Slots(1)}},
				{&Eval{Result: 2, Expr: or.Right, Slots: i64Slots(1)}},
			}},
			&Check{Result: 3, Expr: greater(or, intLit(3)), Slots: i64Slots(1), Selections: []SelectionRef{{Expr: or, Outcome: 0}}},
			&Gate{Cond: 3, Body: []Node{&Eval{Result: 4, Expr: intLit(7), Slots: i64Slots(1)}}},
		},
		Commit: []Mapping{{Target: local("g", i64), Outcome: OutcomeRef{Outcome: 4}, OnSkip: KeepOnSkip}},
	}
}

// checkSelectionTestedPlan is `x = (Loud(10) ÷ (MkStr(1) > "a" && 5 || 7)) >
// 0`, before elaboration: the check's selection is a first, of whose sides a
// last only tests the heap string the comparison inside it builds.
func checkSelectionTestedPlan() *AssignPlan {
	i64, str := testType("I64"), testType("Str")
	and := logicalAnd(greater(call("MkStr", intLit(1)), strLit("a")), intLit(5))
	or := logicalOr(and, intLit(7))
	return &AssignPlan{
		Head: Head{Label: "assign x", Source: `x = (Loud(10) ÷ (MkStr(1) > "a" && 5 || 7)) > 0`},
		Execute: []Node{
			&First{Result: 0, Types: []Type{i64}, Sides: [][]Node{
				{&Last{Result: NoOutcome, Types: []Type{i64}, Sides: [][]Node{
					{&Check{Result: 1, Expr: and.Left.(*ast.InfixExpression), Slots: []Slot{ownedSlot(str)}}},
					{&Eval{Result: 2, Expr: and.Right, Slots: i64Slots(1)}},
				}}},
				{&Eval{Result: 3, Expr: or.Right, Slots: i64Slots(1)}},
			}},
			&Check{Result: 4, Expr: greater(divide(call("Loud", intLit(10)), or), intLit(0)), Slots: i64Slots(1), Selections: []SelectionRef{{Expr: or, Outcome: 0}}},
		},
		Commit: []Mapping{{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 4}, OnSkip: KeepOnSkip}},
	}
}

// checkAndPlan is `x = ((1 > 9 || Loud(2)) + (MkStr(1) > "a" && Loud(3))) >
// 0`, before elaboration: the check takes the && apart, only testing the heap
// string its comparison builds, and its final side stands in its place, work
// the check runs after the ||.
func checkAndPlan() *AssignPlan {
	i64, str := testType("I64"), testType("Str")
	or := logicalOr(greater(intLit(1), intLit(9)), call("Loud", intLit(2)))
	tested := greater(call("MkStr", intLit(1)), strLit("a"))
	and := logicalAnd(tested, call("Loud", intLit(3)))
	return &AssignPlan{
		Head: Head{Label: "assign x", Source: `x = ((1 > 9 || Loud(2)) + (MkStr(1) > "a" && Loud(3))) > 0`},
		Execute: []Node{
			&Check{Result: 0, Expr: tested, Slots: []Slot{ownedSlot(str)}},
			&First{Result: 1, Types: []Type{i64}, Sides: [][]Node{
				{&Check{Result: 2, Expr: or.Left.(*ast.InfixExpression), Slots: i64Slots(1)}},
				{&Eval{Result: 3, Expr: or.Right, Slots: i64Slots(1)}},
			}},
			&Check{Result: 4, Expr: greater(plus(or, and), intLit(0)), Slots: i64Slots(1), Selections: []SelectionRef{{Expr: tested, Outcome: 0, Tested: true}, {Expr: or, Outcome: 1}}},
		},
		Commit: []Mapping{{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 4}, OnSkip: KeepOnSkip}},
	}
}

// operatorPlan is `x = ((a > 9 || 4) + (MkStr(1) > "a" && d[0])) + (n > 1)`,
// before elaboration: an eval that reads every kind of selection, in the order
// they run, and only tests the heap string one of its comparisons builds.
func operatorPlan() *AssignPlan {
	i64, str := testType("I64"), testType("Str")
	or := logicalOr(greater(ident("a"), intLit(9)), intLit(4))
	tested := greater(call("MkStr", intLit(1)), strLit("a"))
	r0 := read("d", 0)
	plain := greater(ident("n"), intLit(1))
	return &AssignPlan{
		Head: Head{Label: "assign x", Source: `x = ((a > 9 || 4) + (MkStr(1) > "a" && d[0])) + (n > 1)`},
		Execute: []Node{
			&Check{Result: 0, Expr: plain, Slots: i64Slots(1)},
			&Check{Result: 1, Expr: tested, Slots: []Slot{ownedSlot(str)}},
			&Eval{Result: 2, Expr: r0, Slots: i64Slots(1), Checked: true},
			&First{Result: 3, Types: []Type{i64}, Sides: [][]Node{
				{&Check{Result: 4, Expr: or.Left.(*ast.InfixExpression), Slots: i64Slots(1)}},
				{&Eval{Result: 5, Expr: or.Right, Slots: i64Slots(1)}},
			}},
			&Eval{Result: 6, Expr: plus(plus(or, logicalAnd(tested, r0)), plain), Slots: i64Slots(1), Selections: []SelectionRef{
				{Expr: plain, Outcome: 0}, {Expr: tested, Outcome: 1, Tested: true}, {Expr: r0, Outcome: 2}, {Expr: or, Outcome: 3},
			}},
		},
		Commit: []Mapping{{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 6}, OnSkip: KeepOnSkip}},
	}
}

// operatorFallbackPlan is `x = (a > 9 || 4) + 1`, before elaboration: the ||
// the eval reads cannot fail, so the eval always yields.
func operatorFallbackPlan() *AssignPlan {
	i64 := testType("I64")
	or := logicalOr(greater(ident("a"), intLit(9)), intLit(4))
	return &AssignPlan{
		Head: Head{Label: "assign x", Source: "x = (a > 9 || 4) + 1"},
		Execute: []Node{
			&First{Result: 0, Types: []Type{i64}, Sides: [][]Node{
				{&Check{Result: 1, Expr: or.Left.(*ast.InfixExpression), Slots: i64Slots(1)}},
				{&Eval{Result: 2, Expr: or.Right, Slots: i64Slots(1)}},
			}},
			&Eval{Result: 3, Expr: plus(or, intLit(1)), Slots: i64Slots(1), Selections: []SelectionRef{{Expr: or, Outcome: 0}}},
		},
		Commit: []Mapping{{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 3}}},
	}
}

// deepLastCheckPlan is `s = n > 0 && (MkStr(a) > "a" && h || sarr[8] > "b")`,
// before elaboration: a check only tested inside a last nested inside a first
// inside another last.
func deepLastCheckPlan() *AssignPlan {
	str := testType("Str")
	r8 := read("sarr", 8)
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = n > 0 && (MkStr(a) > "a" && h || sarr[8] > "b")`},
		Execute: []Node{&Last{Result: 0, Types: []Type{str}, Sides: [][]Node{
			{&Check{Result: 1, Expr: greater(ident("n"), intLit(0)), Slots: []Slot{unmanagedSlot(testType("I64"))}}},
			{&First{Result: NoOutcome, Types: []Type{str}, Sides: [][]Node{
				{&Last{Result: NoOutcome, Types: []Type{str}, Sides: [][]Node{
					{&Check{Result: 2, Expr: greater(call("MkStr", ident("a")), strLit("a")), Slots: []Slot{ownedSlot(str)}}},
					{&Eval{Result: 3, Expr: ident("h"), Slots: []Slot{borrowedSlot(str, "h")}}},
				}}},
				{
					&Eval{Result: 4, Expr: r8, Slots: []Slot{ownedSlot(str)}, Checked: true},
					&Check{Result: 5, Expr: greater(r8, strLit("b")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: r8, Outcome: 4}}},
				},
			}}},
		}}},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip}},
	}
}

// checkedConcatFallbackPlan is `s = ((sarr[i] ⊕ "!") > "a") || h`, before
// elaboration: the checked read splits out before its check and is only read
// by the concatenation, so it gets a Read drop after the check, and the check
// gets a Skipped drop before the fallback.
func checkedConcatFallbackPlan() *AssignPlan {
	str := testType("Str")
	ri := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident("sarr"), Range: ident("i")}
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = ((sarr[i] ⊕ "!") > "a") || h`},
		Execute: []Node{&First{Result: 0, Types: []Type{str}, Sides: [][]Node{
			{
				&Eval{Result: 1, Expr: ri, Slots: []Slot{ownedSlot(str)}, Checked: true},
				&Check{Result: 2, Expr: greater(concat(ri, strLit("!")), strLit("a")), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: ri, Outcome: 1}}},
			},
			{&Eval{Result: 3, Expr: ident("h"), Slots: []Slot{borrowedSlot(str, "h")}}},
		}}},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}}},
	}
}

// twoReadCheckFallbackPlan is `s = (sarr[i] > sarr[j]) || h`, before
// elaboration: the first read's ownership is taken by the check (so it gets an
// Exit drop if the second read fails), while the second read is only read by
// the comparison (so it gets a Read drop after the check).
func twoReadCheckFallbackPlan() *AssignPlan {
	str := testType("Str")
	ri := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident("sarr"), Range: ident("i")}
	rj := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident("sarr"), Range: ident("j")}
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = (sarr[i] > sarr[j]) || h`},
		Execute: []Node{&First{Result: 0, Types: []Type{str}, Sides: [][]Node{
			{
				&Eval{Result: 1, Expr: ri, Slots: []Slot{ownedSlot(str)}, Checked: true},
				&Eval{Result: 2, Expr: rj, Slots: []Slot{ownedSlot(str)}, Checked: true},
				&Check{Result: 3, Expr: greater(ri, rj), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: ri, Outcome: 1}, {Expr: rj, Outcome: 2}}},
			},
			{&Eval{Result: 4, Expr: ident("h"), Slots: []Slot{borrowedSlot(str, "h")}}},
		}}},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}}},
	}
}

// divideTwoReadsPlan is `x = (10 ÷ a[i]) + (20 ÷ b[j])`, before elaboration:
// both checked reads split out before the arithmetic eval so an OOB read in
// b[j] suppresses the division on a[i].
func divideTwoReadsPlan() *AssignPlan {
	i64 := testType("I64")
	ra := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident("a"), Range: ident("i")}
	rb := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident("b"), Range: ident("j")}
	return &AssignPlan{
		Head: Head{Label: "assign x", Source: `x = (10 ÷ a[i]) + (20 ÷ b[j])`},
		Execute: []Node{
			&Eval{Result: 0, Expr: ra, Slots: i64Slots(1), Checked: true},
			&Eval{Result: 1, Expr: rb, Slots: i64Slots(1), Checked: true},
			&Eval{Result: 2, Expr: plus(divide(intLit(10), ra), divide(intLit(20), rb)), Slots: i64Slots(1), Selections: []SelectionRef{{Expr: ra, Outcome: 0}, {Expr: rb, Outcome: 1}}},
		},
		Commit: []Mapping{{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 2}, OnSkip: KeepOnSkip}},
	}
}

// nestedReadCheckPlan is `x = a[b[i]] > 0`, before elaboration: the inner read
// b[i] precedes a[b[i]] in post-order, and the check binds the outer read.
func nestedReadCheckPlan() *AssignPlan {
	i64 := testType("I64")
	inner := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident("b"), Range: ident("i")}
	outer := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident("a"), Range: inner}
	return &AssignPlan{
		Head: Head{Label: "assign x", Source: `x = a[b[i]] > 0`},
		Execute: []Node{
			&Eval{Result: 0, Expr: inner, Slots: i64Slots(1), Checked: true},
			&Eval{Result: 1, Expr: outer, Slots: i64Slots(1), Checked: true, Selections: []SelectionRef{{Expr: inner, Outcome: 0}}},
			&Check{Result: 2, Expr: greater(outer, intLit(0)), Slots: i64Slots(1), Selections: []SelectionRef{{Expr: outer, Outcome: 1}}},
		},
		Commit: []Mapping{{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 2}, OnSkip: KeepOnSkip}},
	}
}

// mixedNestedReadsPlan is `s = sarr[k] ⊕ mat[i][arr[j]]`, before elaboration:
// exercises Exit drops of an earlier live owned read across a nested selection
// subtree (`mat[i]`, `arr[j]`, `mat[i][arr[j]]`).
func mixedNestedReadsPlan() *AssignPlan {
	str, row := testType("Str"), testType("[Str]")
	rk := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident("sarr"), Range: ident("k")}
	ri := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident("mat"), Range: ident("i")}
	rj := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ident("arr"), Range: ident("j")}
	rm := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: ri, Range: rj}
	return &AssignPlan{
		Head: Head{Label: "assign s", Source: `s = sarr[k] ⊕ mat[i][arr[j]]`},
		Execute: []Node{
			&Eval{Result: 0, Expr: rk, Slots: []Slot{ownedSlot(str)}, Checked: true},
			&Eval{Result: 1, Expr: ri, Slots: []Slot{ownedSlot(row)}, Checked: true},
			&Eval{Result: 2, Expr: rj, Slots: i64Slots(1), Checked: true},
			&Eval{Result: 3, Expr: rm, Slots: []Slot{ownedSlot(str)}, Checked: true, Selections: []SelectionRef{{Expr: ri, Outcome: 1}, {Expr: rj, Outcome: 2}}},
			&Eval{Result: 4, Expr: concat(rk, rm), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: rk, Outcome: 0}, {Expr: rm, Outcome: 3}}},
		},
		Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 4}, OnSkip: KeepOnSkip}},
	}
}

// lastFirstAt is side j, a first, of the last that is node i of p's execute
// region.
func lastFirstAt(p *AssignPlan, i, j int) *First { return lastAt(p, i).Sides[j][0].(*First) }

// lastAt is node i of p's execute region, a last.
func lastAt(p *AssignPlan, i int) *Last { return p.Execute[i].(*Last) }

// evalAt is node i of p's execute region, an eval.
func evalAt(p *AssignPlan, i int) *Eval { return p.Execute[i].(*Eval) }

// firstAt is node i of p's execute region, a first.
func firstAt(p *AssignPlan, i int) *First { return p.Execute[i].(*First) }

// sideEvalAt is side j of the first that is node i of p's execute region, an
// eval.
func sideEvalAt(p *AssignPlan, i, j int) *Eval { return firstAt(p, i).Sides[j][0].(*Eval) }

// sideLastAt is side j of the first that is node i of p's execute region, a
// last.
func sideLastAt(p *AssignPlan, i, j int) *Last { return firstAt(p, i).Sides[j][0].(*Last) }

func TestValidateAccepts(t *testing.T) {
	scalarSwap := swapPlan()
	Elaborate(scalarSwap)
	heapSwap := heapSwapPlan()
	Elaborate(heapSwap)
	replace := replacePlan()
	Elaborate(replace)
	firstCheck := firstCheckPlan()
	Elaborate(firstCheck)
	firstLast := firstLastPlan()
	Elaborate(firstLast)
	testedFirst := testedFirstPlan()
	Elaborate(testedFirst)
	readGate := readGatePlan()
	Elaborate(readGate)
	testedRead := testedReadPlan()
	Elaborate(testedRead)
	gateList := gateListPlan()
	Elaborate(gateList)
	checkSelection := checkSelectionPlan()
	Elaborate(checkSelection)
	checkSelectionGate := checkSelectionGatePlan()
	Elaborate(checkSelectionGate)
	checkAnd := checkAndPlan()
	Elaborate(checkAnd)
	operator := operatorPlan()
	Elaborate(operator)
	operatorFallback := operatorFallbackPlan()
	Elaborate(operatorFallback)
	checkedConcat := checkedConcatFallbackPlan()
	Elaborate(checkedConcat)
	twoReadCheck := twoReadCheckFallbackPlan()
	Elaborate(twoReadCheck)
	divideTwoReads := divideTwoReadsPlan()
	Elaborate(divideTwoReads)
	nestedReadCheck := nestedReadCheckPlan()
	Elaborate(nestedReadCheck)
	mixedNested := mixedNestedReadsPlan()
	Elaborate(mixedNested)
	for name, p := range map[string]*AssignPlan{
		"scalar swap":                 scalarSwap,
		"heap swap":                   heapSwap,
		"replace + drop":              replace,
		"check side":                  firstCheck,
		"&& side":                     firstLast,
		"tested || side":              testedFirst,
		"read gate":                   readGate,
		"tested read":                 testedRead,
		"gate list with all":          gateList,
		"selection in a last's side":  checkSelection,
		"gated check with selection":  checkSelectionGate,
		"check taking an && apart":    checkAnd,
		"conditions under operators":  operator,
		"|| under an operator":        operatorFallback,
		"checked concat + fallback":   checkedConcat,
		"two-read check + fallback":   twoReadCheck,
		"eval with two checked reads": divideTwoReads,
		"nested read in check":        nestedReadCheck,
		"mixed nested reads":          mixedNested,
	} {
		if err := Validate(p, sameSpelling); err != nil {
			t.Fatalf("%s: valid plan rejected: %v", name, err)
		}
	}
}

// Plan §8: elaboration derives transfers and releases from the annotations.
func TestElaborate(t *testing.T) {
	str := testType("Str")
	pairs := greater(tuple("Pair", 1, 2), tuple("Pair", 0, 5))
	pairsOr := logicalOr(pairs, tuple("Pair", 7, 8))
	r0 := read("d", 0)
	cases := []struct {
		name      string
		plan      *AssignPlan
		transfers [][]Transfer
		releases  Releases
	}{
		{"scalar swap stores", swapPlan(), [][]Transfer{{Store}, {Store}}, Releases{}},
		{"heap swap moves both old values, copies nothing", heapSwapPlan(), [][]Transfer{{Move}, {Move}}, Releases{}},
		{"owned replacement moves and releases the old value", replacePlan(), [][]Transfer{{Move}, {Store}},
			Releases{Discarded: []OutcomeRef{{Outcome: 1}}, Replaced: []string{"x"}}},
		{"duplicate source: first takes, second copies", &AssignPlan{
			Head: Head{Label: "assign d1, d2", Source: "d1, d2 = d1, d1"},
			Execute: []Node{
				&Eval{Result: 0, Expr: ident("d1"), Slots: []Slot{borrowedSlot(str, "d1")}},
				&Eval{Result: 1, Expr: ident("d1"), Slots: []Slot{borrowedSlot(str, "d1")}},
			},
			Commit: []Mapping{
				{Target: heapLocal("d1", str), Outcome: OutcomeRef{Outcome: 0}},
				{Target: heapLocal("d2", str), Outcome: OutcomeRef{Outcome: 1}},
			},
		}, [][]Transfer{{Move}, {Copy}}, Releases{Replaced: []string{"d2"}}},
		{"borrow of a surviving owner copies", &AssignPlan{
			Head:    Head{Label: "assign t", Source: "t = s"},
			Execute: []Node{&Eval{Result: 0, Expr: ident("s"), Slots: []Slot{borrowedSlot(str, "s")}}},
			Commit:  []Mapping{{Target: Target{Kind: LocalTarget, Name: "t", Type: str, TypeOwnsHeap: true, Fresh: true}, Outcome: OutcomeRef{Outcome: 0}}},
		}, [][]Transfer{{Copy}}, Releases{}},
		{"unmanaged into an owning target is copied", &AssignPlan{
			Head:    Head{Label: "assign s", Source: `s = "hi"`},
			Execute: []Node{&Eval{Result: 0, Expr: strLit("hi"), Slots: []Slot{unmanagedSlot(str)}}},
			Commit:  []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}}},
		}, [][]Transfer{{Copy}}, Releases{Replaced: []string{"s"}}},
		{"heap transfer into a non-owning fresh target is legal", &AssignPlan{
			Head:    Head{Label: "assign other", Source: "other = text"},
			Execute: []Node{&Eval{Result: 0, Expr: ident("text"), Slots: []Slot{borrowedSlot(str, "text")}}},
			Commit:  []Mapping{{Target: Target{Kind: LocalTarget, Name: "other", Type: str, Fresh: true}, Outcome: OutcomeRef{Outcome: 0}}},
		}, [][]Transfer{{Copy}}, Releases{}},
		{"widened binding releases its held value on a plain store", &AssignPlan{
			Head:    Head{Label: "assign other", Source: `other = "new"`},
			Execute: []Node{&Eval{Result: 0, Expr: strLit("new"), Slots: []Slot{unmanagedSlot(str)}}},
			Commit:  []Mapping{{Target: widenedLocal("other", str), Outcome: OutcomeRef{Outcome: 0}}},
		}, [][]Transfer{{Store}}, Releases{Replaced: []string{"other"}}},
		{"widened owner is taken by a moved borrow", &AssignPlan{
			Head: Head{Label: "assign a, other", Source: "a, other = other, a"},
			Execute: []Node{
				&Eval{Result: 0, Expr: ident("other"), Slots: []Slot{borrowedSlot(str, "other")}},
				&Eval{Result: 1, Expr: ident("a"), Slots: []Slot{borrowedSlot(str, "a")}},
			},
			Commit: []Mapping{
				{Target: heapLocal("a", str), Outcome: OutcomeRef{Outcome: 0}},
				{Target: widenedLocal("other", str), Outcome: OutcomeRef{Outcome: 1}},
			},
		}, [][]Transfer{{Move}, {Move}}, Releases{}},
		{"discarded borrow releases nothing", &AssignPlan{
			Head:    Head{Label: "assign _", Source: "_ = h"},
			Execute: []Node{&Eval{Result: 0, Expr: ident("h"), Slots: []Slot{borrowedSlot(str, "h")}}},
			Commit:  []Mapping{{Target: Target{Kind: DiscardTarget}, Outcome: OutcomeRef{Outcome: 0}}},
		}, [][]Transfer{{Store}}, Releases{}},
		{"output releases the value it held, as a local does", joinPlan(), [][]Transfer{{Move}},
			Releases{Replaced: []string{"res"}}},
		{"swapped outputs take each other's old values", &AssignPlan{
			Head: Head{Label: "assign a, b", Func: "Str, Str = Swap(Str, Str)", Source: "a, b = b, a"},
			Execute: []Node{
				&Eval{Result: 0, Expr: ident("b"), Slots: []Slot{borrowedSlot(str, "b")}},
				&Eval{Result: 1, Expr: ident("a"), Slots: []Slot{borrowedSlot(str, "a")}},
			},
			Commit: []Mapping{
				{Target: heapOutput("a", str), Outcome: OutcomeRef{Outcome: 0}},
				{Target: heapOutput("b", str), Outcome: OutcomeRef{Outcome: 1}},
			},
		}, [][]Transfer{{Move}, {Move}}, Releases{}},
		{"a skipped owned read builds nothing, a discarded one releases where built, an old value where replaced", skipPlan(),
			[][]Transfer{{Move}, {Move}, {Store}}, Releases{
				Discarded: []OutcomeRef{{Outcome: 2}},
				Replaced:  []string{"kept"},
			}},
		{"a borrow copies when its owner's replacement may skip", &AssignPlan{
			Head: Head{Label: "assign a, b", Source: "a, b = b, sarr[9]"},
			Execute: []Node{
				&Eval{Result: 0, Expr: ident("b"), Slots: []Slot{borrowedSlot(str, "b")}},
				&Eval{Result: 1, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true},
			},
			Commit: []Mapping{
				{Target: heapLocal("a", str), Outcome: OutcomeRef{Outcome: 0}},
				{Target: heapLocal("b", str), Outcome: OutcomeRef{Outcome: 1}, OnSkip: KeepOnSkip},
			},
		}, [][]Transfer{{Copy}, {Move}}, Releases{Replaced: []string{"a", "b"}}},
		{"a first moves its owned side, copies its borrowed one, and builds nothing on OOB", firstPlan(),
			[][]Transfer{{Move, Copy}}, Releases{Replaced: []string{"s"}}},
		{"a side of a first copies though its owner is replaced", &AssignPlan{
			Head: Head{Label: "assign a, b", Source: `a, b = sarr[9] || b, "new"`},
			Execute: []Node{
				&First{Result: 0, Types: []Type{str}, Sides: [][]Node{
					{&Eval{Result: 1, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true}},
					{&Eval{Result: 2, Expr: ident("b"), Slots: []Slot{borrowedSlot(str, "b")}}},
				}},
				&Eval{Result: 3, Expr: strLit("new"), Slots: []Slot{unmanagedSlot(str)}},
			},
			Commit: []Mapping{
				{Target: heapLocal("a", str), Outcome: OutcomeRef{Outcome: 0}},
				{Target: heapLocal("b", str), Outcome: OutcomeRef{Outcome: 3}},
			},
		}, [][]Transfer{{Move, Copy}, {Copy}}, Releases{Replaced: []string{"a", "b"}}},
		{"a discarded first releases each owned side where it built", &AssignPlan{
			Head: Head{Label: "assign _", Source: `_ = sarr[9] || h ⊕ "?"`},
			Execute: []Node{&First{Result: 0, Types: []Type{str}, Sides: [][]Node{
				{&Eval{Result: 1, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}, Checked: true}},
				{&Eval{Result: 2, Expr: concat(ident("h"), strLit("?")), Slots: []Slot{ownedSlot(str)}}},
			}}},
			Commit: []Mapping{{Target: Target{Kind: DiscardTarget}, Outcome: OutcomeRef{Outcome: 0}}},
		}, [][]Transfer{{Store, Store}}, Releases{Discarded: []OutcomeRef{{Outcome: 1}, {Outcome: 2}}}},
		{"a first takes a last side's value from its final side, and releases what the side's check built", firstLastPlan(),
			[][]Transfer{{Move, Copy}}, Releases{Tested: []OutcomeRef{{Outcome: 1}}, Replaced: []string{"t"}}},
		{"a first whose last side is a checked read builds nothing on OOB", chainPlan(),
			[][]Transfer{{Store}, {Move, Move, Move}, {Store}}, Releases{}},
		{"a gate releases what its check built, and its region's read builds nothing on OOB", gatePlan(),
			[][]Transfer{{Move}}, Releases{Tested: []OutcomeRef{{Outcome: 1}}, Replaced: []string{"s"}}},
		{"a gate's last releases what each of its checks built", lastGatePlan(),
			[][]Transfer{{Copy}}, Releases{Tested: []OutcomeRef{{Outcome: 2}}, Replaced: []string{"s"}}},
		{"a value last moves its final side and releases the side it only tested", lastValuePlan(),
			[][]Transfer{{Move}}, Releases{Tested: []OutcomeRef{{Outcome: 2}}, Replaced: []string{"s"}}},
		{"a gate's first releases what each of its checks built", firstGatePlan(),
			[][]Transfer{{Copy}}, Releases{Tested: []OutcomeRef{{Outcome: 2}}, Replaced: []string{"s"}}},
		{"a first a last only tests releases what its eval and its check built", testedFirstPlan(),
			[][]Transfer{{Store}}, Releases{Tested: []OutcomeRef{{Outcome: 1}, {Outcome: 2}}}},
		{"a last takes a final first's value from either side, and releases each check where it failed", finalFirstPlan(),
			[][]Transfer{{Move, Move}}, Releases{Skipped: []OutcomeRef{{Outcome: 3}, {Outcome: 5}}, Replaced: []string{"s"}}},
		{"a first takes a last side's value from each node its final first holds", nestedFirstPlan(),
			[][]Transfer{{Move, Move, Copy}}, Releases{Skipped: []OutcomeRef{{Outcome: 3}, {Outcome: 5}}, Replaced: []string{"s"}}},
		{"a check is only tested in a last however deep the last sits", deepLastCheckPlan(),
			[][]Transfer{{Copy, Move}}, Releases{Tested: []OutcomeRef{{Outcome: 2}}, Skipped: []OutcomeRef{{Outcome: 5}}, Replaced: []string{"s"}}},
		{"a checked concat drops its read right after the check and its concat on fallback", checkedConcatFallbackPlan(),
			[][]Transfer{{Move, Copy}}, Releases{
				Read:     []OutcomeRef{{Outcome: 1}},
				Skipped:  []OutcomeRef{{Outcome: 2}},
				Replaced: []string{"s"},
			}},
		{"a two-read check takes its left read, drops it on right OOB, and drops its right read after comparing", twoReadCheckFallbackPlan(),
			[][]Transfer{{Move, Copy}}, Releases{
				Read:     []OutcomeRef{{Outcome: 2}},
				Exit:     []OutcomeRef{{Outcome: 1}},
				Skipped:  []OutcomeRef{{Outcome: 3}},
				Replaced: []string{"s"},
			}},
		{"nested owned selections drop live earlier reads on every failing exit in the subtree", mixedNestedReadsPlan(),
			[][]Transfer{{Move}}, Releases{
				Read:     []OutcomeRef{{Outcome: 1}, {Outcome: 0}, {Outcome: 3}},
				Exit:     []OutcomeRef{{Outcome: 1}, {Outcome: 0}},
				Replaced: []string{"s"},
			}},
		{"a borrow under a last takes nothing: its checks may fail", &AssignPlan{
			Head: Head{Label: "assign a, b", Source: "a, b = n > 0 && b, a"},
			Execute: []Node{
				&Last{Result: 0, Types: []Type{str}, Sides: [][]Node{
					{&Check{Result: 1, Expr: greater(ident("n"), intLit(0)), Slots: []Slot{unmanagedSlot(testType("I64"))}}},
					{&Eval{Result: 2, Expr: ident("b"), Slots: []Slot{borrowedSlot(str, "b")}}},
				}},
				&Eval{Result: 3, Expr: ident("a"), Slots: []Slot{borrowedSlot(str, "a")}},
			},
			Commit: []Mapping{
				{Target: heapLocal("a", str), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip},
				{Target: heapLocal("b", str), Outcome: OutcomeRef{Outcome: 3}},
			},
		}, [][]Transfer{{Copy}, {Copy}}, Releases{Replaced: []string{"a", "b"}}},
		{"a check's value moves where it holds and is released where it failed", checkPlan(),
			[][]Transfer{{Move}}, Releases{Skipped: []OutcomeRef{{Outcome: 0}}, Replaced: []string{"s"}}},
		{"a borrowed check takes nothing: its comparison may fail", &AssignPlan{
			Head: Head{Label: "assign a, b", Source: `a, b = b > "", a`},
			Execute: []Node{
				&Check{Result: 0, Expr: greater(ident("b"), strLit("")), Slots: []Slot{borrowedSlot(str, "b")}},
				&Eval{Result: 1, Expr: ident("a"), Slots: []Slot{borrowedSlot(str, "a")}},
			},
			Commit: []Mapping{
				{Target: heapLocal("a", str), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip},
				{Target: heapLocal("b", str), Outcome: OutcomeRef{Outcome: 1}},
			},
		}, [][]Transfer{{Copy}, {Copy}}, Releases{Replaced: []string{"a", "b"}}},
		{"a value last ending in a check moves its final side and releases the side it only tested", &AssignPlan{
			Head: Head{Label: "assign s", Source: `s = MkStr(n) > "a" && MkStr(x) > "b"`},
			Execute: []Node{&Last{Result: 0, Types: []Type{str}, Sides: [][]Node{
				{&Check{Result: 1, Expr: greater(call("MkStr", ident("n")), strLit("a")), Slots: []Slot{ownedSlot(str)}}},
				{&Check{Result: 2, Expr: greater(call("MkStr", ident("x")), strLit("b")), Slots: []Slot{ownedSlot(str)}}},
			}}},
			Commit: []Mapping{{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip}},
		}, [][]Transfer{{Move}}, Releases{Tested: []OutcomeRef{{Outcome: 1}}, Skipped: []OutcomeRef{{Outcome: 2}}, Replaced: []string{"s"}}},
		{"a gate releases every slot its check built", &AssignPlan{
			Head: Head{Label: "assign g", Source: `g = PairStr(3, 1) > PairStr(2, 0) "match"`},
			Execute: []Node{
				&Check{Result: 0, Expr: greater(tuple("PairStr", 3, 1), tuple("PairStr", 2, 0)), Slots: []Slot{ownedSlot(str), ownedSlot(str)}},
				&Gate{Cond: 0, Body: []Node{&Eval{Result: 1, Expr: strLit("match"), Slots: []Slot{unmanagedSlot(str)}}}},
			},
			Commit: []Mapping{{Target: Target{Kind: LocalTarget, Name: "g", Type: str, TypeOwnsHeap: true, Fresh: true}, Outcome: OutcomeRef{Outcome: 1}, OnSkip: ZeroOnSkip}},
		}, [][]Transfer{{Copy}}, Releases{Tested: []OutcomeRef{{Outcome: 0, Slot: 0}, {Outcome: 0, Slot: 1}}}},
		{"a discarded slot is released wherever it was built, needed or not", discardedUnneededPlan(),
			[][]Transfer{{Move, Move}, {Store, Store}}, Releases{
				Skipped:   []OutcomeRef{{Outcome: 1, Slot: 0}},
				Unneeded:  []OutcomeRef{{Outcome: 2, Slot: 0}},
				Discarded: []OutcomeRef{{Outcome: 1, Slot: 1}, {Outcome: 2, Slot: 1}},
			}},
		{"a first's discarded slots are listed side by side, as the lowering frees them", discardedFirstPlan(),
			[][]Transfer{{Store, Store}, {Store, Store}}, Releases{
				Discarded: []OutcomeRef{{Outcome: 1, Slot: 0}, {Outcome: 1, Slot: 1}, {Outcome: 2, Slot: 0}, {Outcome: 2, Slot: 1}},
			}},
		{"an operator builds only the slots needed, so none is built unneeded", &AssignPlan{
			Head: Head{Label: "assign hoA, hoB", Source: `hoA, hoB = PairStr(3, 1) > PairStr(1, 5) || (PairStr(9, 9) ⊕ "?")`},
			Execute: []Node{&First{Result: 0, Types: []Type{str, str}, Sides: [][]Node{
				{&Check{Result: 1, Expr: greater(tuple("PairStr", 3, 1), tuple("PairStr", 1, 5)), Slots: []Slot{ownedSlot(str), ownedSlot(str)}}},
				{&Eval{Result: 2, Expr: concat(tuple("PairStr", 9, 9), strLit("?")), Slots: []Slot{ownedSlot(str), ownedSlot(str)}}},
			}}},
			Commit: []Mapping{
				{Target: heapLocal("hoA", str), Outcome: OutcomeRef{Outcome: 0, Slot: 0}},
				{Target: heapLocal("hoB", str), Outcome: OutcomeRef{Outcome: 0, Slot: 1}},
			},
		}, [][]Transfer{{Move, Move}, {Move, Move}}, Releases{
			Skipped:  []OutcomeRef{{Outcome: 1, Slot: 0}, {Outcome: 1, Slot: 1}},
			Replaced: []string{"hoA", "hoB"},
		}},
		{"a side after a check of one slot runs whole or not at all", &AssignPlan{
			Head: Head{Label: "assign x, y", Source: "x, y = a > 0 && PairStr(3, 1)"},
			Execute: []Node{&Last{Result: 0, Types: []Type{str, str}, Sides: [][]Node{
				{&Check{Result: 1, Expr: greater(ident("a"), intLit(0)), Slots: i64Slots(1)}},
				{&Eval{Result: 2, Expr: tuple("PairStr", 3, 1), Slots: []Slot{ownedSlot(str), ownedSlot(str)}}},
			}}},
			Commit: []Mapping{
				{Target: heapLocal("x", str), Outcome: OutcomeRef{Outcome: 0, Slot: 0}, OnSkip: KeepOnSkip},
				{Target: heapLocal("y", str), Outcome: OutcomeRef{Outcome: 0, Slot: 1}, OnSkip: KeepOnSkip},
			},
		}, [][]Transfer{{Move}, {Move}}, Releases{Replaced: []string{"x", "y"}}},
		{"a call after a side whose slots yield apart can build a slot no one needs, a check of one slot between", &AssignPlan{
			Head: Head{Label: "assign x, y", Source: "x, y = Pair(1, 2) > Pair(0, 5) && a > 0 && PairStr(3, 1)"},
			Execute: []Node{&Last{Result: 0, Types: []Type{str, str}, Sides: [][]Node{
				{&Check{Result: 1, Expr: greater(tuple("Pair", 1, 2), tuple("Pair", 0, 5)), Slots: i64Slots(2)}},
				{&Check{Result: 2, Expr: greater(ident("a"), intLit(0)), Slots: i64Slots(1)}},
				{&Eval{Result: 3, Expr: tuple("PairStr", 3, 1), Slots: []Slot{ownedSlot(str), ownedSlot(str)}}},
			}}},
			Commit: []Mapping{
				{Target: heapLocal("x", str), Outcome: OutcomeRef{Outcome: 0, Slot: 0}, OnSkip: KeepOnSkip},
				{Target: heapLocal("y", str), Outcome: OutcomeRef{Outcome: 0, Slot: 1}, OnSkip: KeepOnSkip},
			},
		}, [][]Transfer{{Move}, {Move}}, Releases{
			Unneeded: []OutcomeRef{{Outcome: 3, Slot: 0}, {Outcome: 3, Slot: 1}},
			Replaced: []string{"x", "y"},
		}},
		{"a call after an eval whose check's slots yield apart can build a slot no one needs", &AssignPlan{
			Head: Head{Label: "assign x, y", Source: "x, y = ((Pair(1, 2) > Pair(0, 5)) + 1) && PairStr(3, 1)"},
			Execute: []Node{&Last{Result: 0, Types: []Type{str, str}, Sides: [][]Node{
				{
					&Check{Result: 1, Expr: pairs, Slots: i64Slots(2)},
					&Eval{Result: 2, Expr: plus(pairs, intLit(1)), Slots: i64Slots(2), Selections: []SelectionRef{{Expr: pairs, Outcome: 1}}},
				},
				{&Eval{Result: 3, Expr: tuple("PairStr", 3, 1), Slots: []Slot{ownedSlot(str), ownedSlot(str)}}},
			}}},
			Commit: []Mapping{
				{Target: heapLocal("x", str), Outcome: OutcomeRef{Outcome: 0, Slot: 0}, OnSkip: KeepOnSkip},
				{Target: heapLocal("y", str), Outcome: OutcomeRef{Outcome: 0, Slot: 1}, OnSkip: KeepOnSkip},
			},
		}, [][]Transfer{{Move}, {Move}}, Releases{
			Unneeded: []OutcomeRef{{Outcome: 3, Slot: 0}, {Outcome: 3, Slot: 1}},
			Replaced: []string{"x", "y"},
		}},
		{"an eval's slots yield together where only an || that cannot fail holds a check whose slots yield apart", &AssignPlan{
			Head: Head{Label: "assign x, y", Source: "x, y = ((Pair(1, 2) > Pair(0, 5) || Pair(7, 8)) + d[0]) && PairStr(3, 1)"},
			Execute: []Node{&Last{Result: 0, Types: []Type{str, str}, Sides: [][]Node{
				{
					&Eval{Result: 1, Expr: r0, Slots: i64Slots(1), Checked: true},
					&First{Result: 2, Types: []Type{testType("I64"), testType("I64")}, Sides: [][]Node{
						{&Check{Result: 3, Expr: pairs, Slots: i64Slots(2)}},
						{&Eval{Result: 4, Expr: pairsOr.Right, Slots: i64Slots(2)}},
					}},
					&Eval{Result: 5, Expr: plus(pairsOr, r0), Slots: i64Slots(2), Selections: []SelectionRef{{Expr: r0, Outcome: 1}, {Expr: pairsOr, Outcome: 2}}},
				},
				{&Eval{Result: 6, Expr: tuple("PairStr", 3, 1), Slots: []Slot{ownedSlot(str), ownedSlot(str)}}},
			}}},
			Commit: []Mapping{
				{Target: heapLocal("x", str), Outcome: OutcomeRef{Outcome: 0, Slot: 0}, OnSkip: KeepOnSkip},
				{Target: heapLocal("y", str), Outcome: OutcomeRef{Outcome: 0, Slot: 1}, OnSkip: KeepOnSkip},
			},
		}, [][]Transfer{{Move}, {Move}}, Releases{Replaced: []string{"x", "y"}}},
		{"a call below a selection whose need is partial can build a slot no one needs", &AssignPlan{
			Head: Head{Label: "assign x, y", Source: `x, y = Pair(1, 2) > Pair(0, 5) && (s > "m" || PairStr(3, 1))`},
			Execute: []Node{&Last{Result: 0, Types: []Type{str, str}, Sides: [][]Node{
				{&Check{Result: 1, Expr: greater(tuple("Pair", 1, 2), tuple("Pair", 0, 5)), Slots: i64Slots(2)}},
				{&First{Result: NoOutcome, Types: []Type{str, str}, Sides: [][]Node{
					{&Check{Result: 2, Expr: greater(ident("s"), strLit("m")), Slots: []Slot{borrowedSlot(str, "s")}}, &Align{Result: 3, Types: []Type{str, str}, Source: 2}},
					{&Eval{Result: 4, Expr: tuple("PairStr", 3, 1), Slots: []Slot{ownedSlot(str), ownedSlot(str)}}},
				}}},
			}}},
			Commit: []Mapping{
				{Target: heapLocal("x", str), Outcome: OutcomeRef{Outcome: 0, Slot: 0}, OnSkip: KeepOnSkip},
				{Target: heapLocal("y", str), Outcome: OutcomeRef{Outcome: 0, Slot: 1}, OnSkip: KeepOnSkip},
			},
		}, [][]Transfer{{Copy, Move}, {Copy, Move}}, Releases{
			Unneeded: []OutcomeRef{{Outcome: 4, Slot: 0}, {Outcome: 4, Slot: 1}},
			Replaced: []string{"x", "y"},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			Elaborate(tc.plan)
			for i, m := range tc.plan.Commit {
				if !slices.Equal(m.Transfers, tc.transfers[i]) {
					t.Errorf("mapping %d transfers = %v, want %v", i, m.Transfers, tc.transfers[i])
				}
			}
			if !slices.Equal(tc.plan.Read, tc.releases.Read) ||
				!slices.Equal(tc.plan.Exit, tc.releases.Exit) ||
				!slices.Equal(tc.plan.Tested, tc.releases.Tested) ||
				!slices.Equal(tc.plan.Skipped, tc.releases.Skipped) ||
				!slices.Equal(tc.plan.Unneeded, tc.releases.Unneeded) ||
				!slices.Equal(tc.plan.Discarded, tc.releases.Discarded) ||
				!slices.Equal(tc.plan.Replaced, tc.releases.Replaced) {
				t.Errorf("releases = %+v, want %+v", tc.plan.Releases, tc.releases)
			}
			if err := Validate(tc.plan, sameSpelling); err != nil {
				t.Fatalf("elaborated plan rejected: %v", err)
			}
		})
	}
}

// Plan §8: an element borrow never takes its owner's old value, the whole
// array, even where neither mapping may skip. Until Step 10 can spell a read
// known in bounds, Validate rejects the unchecked read before any mapping, so
// the forced move goes to validateMapping.
func TestElaborateCopiesElementOfReplacedArray(t *testing.T) {
	arr, str := testType("[Str]"), testType("Str")
	p := &AssignPlan{
		Head: Head{Label: "assign sarr, s", Source: "sarr, s = newArr, sarr[0]"},
		Execute: []Node{
			&Eval{Result: 0, Expr: ident("newArr"), Slots: []Slot{borrowedSlot(arr, "newArr")}},
			&Eval{Result: 1, Expr: read("sarr", 0), Slots: []Slot{elementSlot(str, "sarr")}},
		},
		Commit: []Mapping{
			{Target: heapLocal("sarr", arr), Outcome: OutcomeRef{Outcome: 0}},
			{Target: heapLocal("s", str), Outcome: OutcomeRef{Outcome: 1}},
		},
	}
	Elaborate(p)
	if !slices.Equal(p.Commit[1].Transfers, []Transfer{Copy}) || !slices.Equal(p.Replaced, []string{"sarr", "s"}) {
		t.Fatalf("s takes %v and the statement replaces %v, want [copy] and [sarr s]", p.Commit[1].Transfers, p.Replaced)
	}

	p.Commit[1].Transfers = []Transfer{Move}
	want := "target s takes sarr's old value through %t1, which borrows only part of it"
	if err := p.validateMapping(p.Commit[1], str, sameSpelling); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("expected error containing %q, got %v", want, err)
	}
}

// Plan §14: validation invariants.
func TestValidateRejects(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*AssignPlan)
		wantErr string
	}{
		{"NoLabel", func(p *AssignPlan) { p.Label = "" }, "no label"},
		{"NoSource", func(p *AssignPlan) { p.Source = "" }, "no source"},
		{"NoEvals", func(p *AssignPlan) { p.Execute = nil }, "no evals"},
		{"UnknownNode", func(p *AssignPlan) { p.Execute = append(p.Execute, unknownNode(2)) }, "unknown execute node pir.unknownNode"},
		{"SparseResultID", func(p *AssignPlan) { evalAt(p, 1).Result = 2 }, "dense"},
		{"NoSlots", func(p *AssignPlan) { evalAt(p, 0).Slots = nil }, "no output slots"},
		{"NilDiscardedType", func(p *AssignPlan) {
			p.Commit[0].Target = Target{Kind: DiscardTarget}
			evalAt(p, 0).Slots = []Slot{{}}
		}, "slot 0 has no type"},
		{"OwnerWithoutBorrow", func(p *AssignPlan) { evalAt(p, 0).Slots[0].Owner = "b" }, "names owner b but is not borrowed"},
		{"BorrowWithoutOwner", func(p *AssignPlan) { evalAt(p, 0).Slots[0].Ownership = Borrowed }, "borrowed from no owner"},
		{"ReadBorrowedFromAnotherOwner", func(p *AssignPlan) {
			evalAt(p, 0).Expr, evalAt(p, 0).Checked = read("arr", 0), true
			evalAt(p, 0).Slots[0] = elementSlot(testType("I64"), "b")
			p.Commit[0].Transfers = []Transfer{Copy}
			p.Commit[0].OnSkip = KeepOnSkip
		}, "eval %t0 slot 0 borrows from b, which does not own what it reads"},
		{"ReadOfTemporaryBorrowed", func(p *AssignPlan) {
			temporary := &ast.ArrayRangeExpression{Token: token.Token{Type: token.LBRACK, Literal: "["}, Array: concat(ident("arr"), ident("more")), Range: intLit(0)}
			evalAt(p, 0).Expr, evalAt(p, 0).Checked = temporary, true
			evalAt(p, 0).Slots[0] = elementSlot(testType("I64"), "arr")
			p.Commit[0].Transfers = []Transfer{Copy}
			p.Commit[0].OnSkip = KeepOnSkip
		}, "eval %t0 slot 0 borrows from arr, which does not own what it reads"},
		{"ReadBorrowedWhole", func(p *AssignPlan) {
			evalAt(p, 0).Expr, evalAt(p, 0).Checked = read("arr", 0), true
			evalAt(p, 0).Slots[0] = borrowedSlot(testType("I64"), "arr")
			p.Commit[0].Transfers = []Transfer{Copy}
			p.Commit[0].OnSkip = KeepOnSkip
		}, "eval %t0 slot 0 has whole true for its borrow from arr, and only a read of the name itself is whole"},
		{"NameBorrowedInPart", func(p *AssignPlan) {
			evalAt(p, 0).Slots[0] = elementSlot(testType("I64"), "b")
			p.Commit[0].Transfers = []Transfer{Copy}
		}, "eval %t0 slot 0 has whole false for its borrow from b, and only a read of the name itself is whole"},
		{"UnknownOwnership", func(p *AssignPlan) { evalAt(p, 0).Slots[0].Ownership = 9 }, "unknown ownership"},
		{"MissingMapping", func(p *AssignPlan) { p.Commit = p.Commit[:1] }, "1 mappings for 2 outcome slots"},
		{"UnnamedLocal", func(p *AssignPlan) { p.Commit[0].Target.Name = "" }, "binding target has no name"},
		{"OutputOutsideFunction", func(p *AssignPlan) { p.Commit[0].Target.Kind = OutputTarget }, "output target a outside a function body"},
		{"FreshOutput", func(p *AssignPlan) {
			p.Func = "I64, I64 = Swap(I64, I64)"
			p.Commit[0].Target.Kind = OutputTarget
			p.Commit[0].Target.Fresh = true
		}, "output target a is fresh"},
		{"TypeMismatch", func(p *AssignPlan) { evalAt(p, 0).Slots[0].Type = testType("F64") }, "target I64 a mapped to incompatible outcome %t0 slot 0 of type F64"},
		{"NamedDiscard", func(p *AssignPlan) { p.Commit[0].Target = Target{Kind: DiscardTarget, Name: "x"} }, "discard target carries"},
		{"TypedDiscard", func(p *AssignPlan) { p.Commit[0].Target = Target{Kind: DiscardTarget, Type: testType("I64")} }, "discard target carries"},
		{"OwningDiscard", func(p *AssignPlan) { p.Commit[0].Target = Target{Kind: DiscardTarget, TypeOwnsHeap: true} }, "discard target carries"},
		{"HoldingDiscard", func(p *AssignPlan) { p.Commit[0].Target = Target{Kind: DiscardTarget, HoldsHeap: true} }, "discard target carries"},
		{"FreshTargetHolds", func(p *AssignPlan) {
			p.Commit[0].Target.Fresh = true
			p.Commit[0].Target.HoldsHeap = true
		}, "fresh target a holds a value"},
		{"DiscardWithTransfer", func(p *AssignPlan) {
			p.Commit[0].Target = Target{Kind: DiscardTarget}
			p.Commit[0].Transfers = []Transfer{Move}
		}, "discard of %t0 slot 0 carries a transfer"},
		{"UnknownOutcome", func(p *AssignPlan) { p.Commit[0].Outcome.Outcome = 5 }, "unknown outcome"},
		{"SlotOutOfRange", func(p *AssignPlan) { p.Commit[0].Outcome.Slot = 3 }, "out of range"},
		{"NegativeOutcome", func(p *AssignPlan) { p.Commit[0].Outcome.Outcome = -1 }, "unknown outcome"},
		{"NegativeSlot", func(p *AssignPlan) { p.Commit[0].Outcome.Slot = -1 }, "out of range"},
		{"DoubleConsume", func(p *AssignPlan) { p.Commit[1].Outcome = p.Commit[0].Outcome }, "consumed twice"},
		{"UnknownTargetKind", func(p *AssignPlan) { p.Commit[0].Target.Kind = 7 }, "unknown target kind"},
		{"UnmanagedMoved", func(p *AssignPlan) { p.Commit[0].Transfers = []Transfer{Move} }, "uses transfer move; ownership requires store"},
		{"UnmanagedIntoOwnerNotCopied", func(p *AssignPlan) { p.Commit[0].Target.TypeOwnsHeap = true }, "uses transfer store; ownership requires copy"},
		{"OwnedNotMoved", func(p *AssignPlan) { evalAt(p, 0).Slots[0].Ownership = Owned }, "uses transfer store; ownership requires move"},
		{"BorrowedNotCopied", func(p *AssignPlan) { evalAt(p, 0).Slots[0] = borrowedSlot(testType("I64"), "b") }, "uses transfer store; ownership requires copy"},
		{"MovedBorrowOfSurvivingOwner", func(p *AssignPlan) {
			evalAt(p, 0).Expr = ident("z")
			evalAt(p, 0).Slots[0] = borrowedSlot(testType("I64"), "z")
			p.Commit[0].Transfers = []Transfer{Move}
		}, "target a takes z's old value, but z is not replaced in this group"},
		{"MovedBorrowOfFreshOwner", func(p *AssignPlan) {
			evalAt(p, 0).Slots[0] = borrowedSlot(testType("I64"), "b")
			p.Commit[0].Transfers = []Transfer{Move}
			p.Commit[1].Target.TypeOwnsHeap = true
			p.Commit[1].Target.Fresh = true
			p.Commit[1].Transfers = []Transfer{Copy}
		}, "b is not replaced in this group"},
		{"MovedBorrowOfOwnerHoldingNothing", func(p *AssignPlan) {
			evalAt(p, 0).Slots[0] = borrowedSlot(testType("I64"), "b")
			p.Commit[0].Transfers = []Transfer{Move}
			p.Commit[1].Target.TypeOwnsHeap = true
			p.Commit[1].Transfers = []Transfer{Copy}
		}, "b is not replaced in this group"},
		{"OwnerReplacedFromUnknownOutcome", func(p *AssignPlan) {
			evalAt(p, 0).Slots[0] = borrowedSlot(testType("I64"), "b")
			p.Commit[0].Transfers = []Transfer{Move}
			p.Commit[1].Target.HoldsHeap = true
			p.Commit[1].Outcome.Outcome = 5
		}, "commit references unknown outcome %t5"},
		{"OwnerTakenTwice", func(p *AssignPlan) {
			evalAt(p, 1).Expr = ident("b")
			evalAt(p, 0).Slots[0] = borrowedSlot(testType("I64"), "b")
			evalAt(p, 1).Slots[0] = borrowedSlot(testType("I64"), "b")
			p.Commit[0].Transfers = []Transfer{Move}
			p.Commit[1].Transfers = []Transfer{Move}
			p.Commit[1].Target.HoldsHeap = true
		}, "b's old value is taken by 2 targets"},
		{"ReplacedNeverReleased", func(p *AssignPlan) { p.Commit[0].Target.HoldsHeap = true }, "a's old value is neither taken nor released"},
		{"ReplacedTakenAndDropped", func(p *AssignPlan) {
			evalAt(p, 0).Slots[0] = borrowedSlot(testType("I64"), "b")
			p.Commit[0].Transfers = []Transfer{Move}
			p.Commit[1].Target.HoldsHeap = true
			p.Replaced = []string{"b"}
		}, "b's old value is both taken and dropped"},
		{"DropOfUnreplacedTarget", func(p *AssignPlan) { p.Replaced = []string{"a"} }, "a holds no replaced value"},
		{"DropOfFreshTarget", func(p *AssignPlan) {
			p.Commit[0].Target.TypeOwnsHeap = true
			p.Commit[0].Target.Fresh = true
			p.Commit[0].Transfers = []Transfer{Copy}
			p.Replaced = []string{"a"}
		}, "a holds no replaced value"},
		{"ReplacedDroppedTwice", func(p *AssignPlan) {
			p.Commit[0].Target.HoldsHeap = true
			p.Replaced = []string{"a", "a"}
		}, "a's old value dropped twice"},
		{"DropOfMappedOutcome", func(p *AssignPlan) { p.Discarded = []OutcomeRef{{Outcome: 0}} }, "not a discarded owned outcome"},
		{"DropOfDiscardedBorrow", func(p *AssignPlan) {
			evalAt(p, 0).Expr = ident("z")
			evalAt(p, 0).Slots[0] = borrowedSlot(testType("I64"), "z")
			p.Commit[0].Target = Target{Kind: DiscardTarget}
			p.Discarded = []OutcomeRef{{Outcome: 0}}
		}, "not a discarded owned outcome"},
		{"DiscardedOwnedNeverReleased", func(p *AssignPlan) {
			evalAt(p, 0).Slots[0].Ownership = Owned
			p.Commit[0].Target = Target{Kind: DiscardTarget}
		}, "discarded owned outcome %t0 slot 0 is never released"},
		{"DiscardedOwnedDroppedTwice", func(p *AssignPlan) {
			evalAt(p, 0).Slots[0].Ownership = Owned
			p.Commit[0].Target = Target{Kind: DiscardTarget}
			p.Discarded = []OutcomeRef{{Outcome: 0}, {Outcome: 0}}
		}, "%t0 slot 0 dropped twice"},
		{"AccessNotChecked", func(p *AssignPlan) { evalAt(p, 0).Expr = read("arr", 0) }, "eval %t0 holds a checked access and is not marked checked"},
		{"CheckedWithoutAccess", func(p *AssignPlan) { evalAt(p, 0).Checked = true }, "eval %t0 is marked checked and is not a checked read"},
		{"AccessInLiteralCell", func(p *AssignPlan) {
			evalAt(p, 0).Expr = &ast.ArrayLiteral{Rows: [][]ast.Expression{{read("arr", 0)}}}
		}, "eval %t0 holds a checked access in a literal cell"},
		{"SkipWithoutPolicy", func(p *AssignPlan) {
			evalAt(p, 0).Expr, evalAt(p, 0).Checked = read("arr", 0), true
		}, "target a = %t0 slot 0 has skip policy none; its outcome and target require keep"},
		{"KeepOnFreshTarget", func(p *AssignPlan) {
			evalAt(p, 0).Expr, evalAt(p, 0).Checked = read("arr", 0), true
			p.Commit[0].Target.Fresh = true
			p.Commit[0].OnSkip = KeepOnSkip
		}, "has skip policy keep; its outcome and target require zero"},
		{"PolicyOnCertainOutcome", func(p *AssignPlan) { p.Commit[0].OnSkip = KeepOnSkip }, "has skip policy keep; its outcome and target require none"},
		{"PolicyOnDiscard", func(p *AssignPlan) {
			evalAt(p, 0).Expr, evalAt(p, 0).Checked = read("arr", 0), true
			p.Commit[0].Target = Target{Kind: DiscardTarget}
			p.Commit[0].OnSkip = KeepOnSkip
		}, "target _ = %t0 slot 0 has skip policy keep; its outcome and target require none"},
		{"MovedBorrowOfOwnerThatMaySkip", func(p *AssignPlan) {
			evalAt(p, 0).Slots[0] = borrowedSlot(testType("I64"), "b")
			p.Commit[0].Transfers = []Transfer{Move}
			evalAt(p, 1).Expr, evalAt(p, 1).Checked = read("arr", 0), true
			p.Commit[1].Target.HoldsHeap = true
			p.Commit[1].OnSkip = KeepOnSkip
		}, "target a takes b's old value, but one of the two mappings may skip without the other"},
		{"MovedBorrowThatMaySkip", func(p *AssignPlan) {
			p.Execute[0] = &Check{Result: 0, Expr: greater(ident("b"), intLit(5)), Slots: []Slot{borrowedSlot(testType("I64"), "b")}}
			p.Commit[0].Transfers = []Transfer{Move}
			p.Commit[0].OnSkip = KeepOnSkip
			p.Commit[1].Target.HoldsHeap = true
		}, "target a takes b's old value, but one of the two mappings may skip without the other"},
		{"SkippedOwnedNeverReleased", func(p *AssignPlan) {
			p.Execute[0] = &Check{Result: 0, Expr: greater(call("MkStr", ident("n")), strLit("a")), Slots: []Slot{ownedSlot(testType("I64"))}}
			p.Commit[0].Transfers = []Transfer{Move}
			p.Commit[0].OnSkip = KeepOnSkip
		}, "owned outcome %t0 slot 0 is never released where it fails"},
		{"SkipDropOfCertainOutcome", func(p *AssignPlan) {
			evalAt(p, 0).Slots[0].Ownership = Owned
			p.Commit[0].Transfers = []Transfer{Move}
			p.Skipped = []OutcomeRef{{Outcome: 0}}
		}, "skip-path drop of %t0 slot 0"},
		{"SkipDropOfCheckedEval", func(p *AssignPlan) {
			evalAt(p, 0).Expr, evalAt(p, 0).Checked = read("arr", 0), true
			evalAt(p, 0).Slots[0].Ownership = Owned
			p.Commit[0].Transfers = []Transfer{Move}
			p.Commit[0].OnSkip = KeepOnSkip
			p.Skipped = []OutcomeRef{{Outcome: 0}}
		}, "skip-path drop of %t0 slot 0"},
		{"SkippedDroppedTwice", func(p *AssignPlan) {
			p.Execute[0] = &Check{Result: 0, Expr: greater(call("MkStr", ident("n")), strLit("a")), Slots: []Slot{ownedSlot(testType("I64"))}}
			p.Commit[0].Transfers = []Transfer{Move}
			p.Commit[0].OnSkip = KeepOnSkip
			p.Skipped = []OutcomeRef{{Outcome: 0}, {Outcome: 0}}
		}, "skipped %t0 slot 0 dropped twice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := swapPlan()
			Elaborate(p)
			tc.mutate(p)
			err := Validate(p, sameSpelling)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}

// Plan §4, §14: a first's invariants, each broken on `s = sarr[9] || h`.
func TestValidateFirstRejects(t *testing.T) {
	str := testType("Str")
	cases := []struct {
		name    string
		mutate  func(*AssignPlan)
		wantErr string
	}{
		{"FirstIDOutOfOrder", func(p *AssignPlan) { firstAt(p, 0).Result = 3 }, "first has result ID 3 where 0 is next; IDs must be dense"},
		{"SparseSideID", func(p *AssignPlan) { sideEvalAt(p, 0, 1).Result = 5 }, "eval 2 has result ID 5; IDs must be dense"},
		{"NoType", func(p *AssignPlan) { firstAt(p, 0).Types = nil }, "first %t0 has no type"},
		{"OneSide", func(p *AssignPlan) { firstAt(p, 0).Sides = firstAt(p, 0).Sides[:1] }, "first %t0 has 1 sides and needs a fallback"},
		{"SideWithTwoSlots", func(p *AssignPlan) {
			sideEvalAt(p, 0, 1).Slots = []Slot{borrowedSlot(str, "h"), borrowedSlot(str, "h")}
		}, "side %t2 of first %t0 has 2 slots"},
		{"SideTypeMismatch", func(p *AssignPlan) { sideEvalAt(p, 0, 1).Slots[0].Type = testType("I64") }, "side %t2 of type I64 does not fit first %t0 of type Str"},
		{"SideCheckedWithoutAccess", func(p *AssignPlan) { sideEvalAt(p, 0, 0).Expr = ident("t") }, "eval %t1 is marked checked and is not a checked read"},
		{"FallbackAfterSideThatCannotFail", func(p *AssignPlan) {
			sideEvalAt(p, 0, 0).Expr, sideEvalAt(p, 0, 0).Checked = ident("t"), false
		}, "side %t1 of first %t0 cannot fail, so the fallback after it would never run"},
		{"MappedSide", func(p *AssignPlan) { p.Commit[0].Outcome.Outcome = 1 }, "commit references %t1, which sits inside first %t0"},
		{"FirstSlotOutOfRange", func(p *AssignPlan) { p.Commit[0].Outcome.Slot = 1 }, "commit references %t0 slot 1 out of range"},
		{"TransferPerSide", func(p *AssignPlan) { p.Commit[0].Transfers = []Transfer{Move} }, "has 1 transfers for the 2 nodes that can supply it"},
		{"BorrowedSideMoved", func(p *AssignPlan) { p.Commit[0].Transfers = []Transfer{Move, Move} }, "target s takes h's old value from %t2, one side of a first"},
		{"OwnedSideNotMoved", func(p *AssignPlan) { p.Commit[0].Transfers = []Transfer{Copy, Copy} }, "target s = %t1 slot 0 uses transfer copy; ownership requires move"},
		{"PolicyOnFirstThatAlwaysYields", func(p *AssignPlan) { p.Commit[0].OnSkip = KeepOnSkip }, "target s = %t0 slot 0 has skip policy keep; its outcome and target require none"},
		{"NoPolicyOnFirstThatMaySkip", func(p *AssignPlan) {
			firstAt(p, 0).Sides[1] = []Node{&Eval{Result: 2, Expr: read("sarr", 8), Slots: []Slot{ownedSlot(str)}, Checked: true}}
		}, "target s = %t0 slot 0 has skip policy none; its outcome and target require keep"},
		{"DiscardedFirstWithTransfer", func(p *AssignPlan) {
			p.Commit[0].Target = Target{Kind: DiscardTarget}
		}, "discard of %t0 slot 0 carries a transfer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := firstPlan()
			Elaborate(p)
			tc.mutate(p)
			err := Validate(p, sameSpelling)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Plan §4, §14: what a first's sides must be, broken on `s = sarr[9] > "a"
// || h`, whose side is a check, and on `t = MkStr(a) > "a" && MkStr(b) || h`,
// whose first side is an && of its own.
func TestValidateFirstSideRejects(t *testing.T) {
	cases := []struct {
		name    string
		plan    func() *AssignPlan
		mutate  func(*AssignPlan)
		wantErr string
	}{
		{"CheckSideUnsplitAccess", firstCheckPlan, func(p *AssignPlan) {
			ch := firstAt(p, 0).Sides[0][1].(*Check)
			ch.Result, ch.Selections = 1, nil
			firstAt(p, 0).Sides[0] = []Node{ch}
		}, "check %t1 has 0 selections, and its expression holds 1"},
		{"CheckSideTypeMismatch", firstCheckPlan, func(p *AssignPlan) {
			firstAt(p, 0).Types = []Type{testType("I64")}
		}, "side %t2 of type Str does not fit first %t0 of type I64"},
		{"FailedCheckSideNeverReleased", firstCheckPlan, func(p *AssignPlan) {
			p.Skipped = nil
		}, "owned outcome %t2 slot 0 is never released where it fails"},
		{"NestedLastBindsOutcome", firstLastPlan, func(p *AssignPlan) {
			sideLastAt(p, 0, 0).Result = 1
		}, "the last in side 1 of first %t0 binds outcome %t1, and a side of a first binds none"},
		{"NestedLastWithOneSide", firstLastPlan, func(p *AssignPlan) {
			l := sideLastAt(p, 0, 0)
			l.Sides = l.Sides[:1]
		}, "the last in side 1 of first %t0 has 1 sides and needs a next"},
		{"NestedLastTypeMismatch", firstLastPlan, func(p *AssignPlan) {
			firstAt(p, 0).Types = []Type{testType("I64")}
		}, "the last in side 1 of type Str does not fit first %t0 of type I64"},
		{"SparseIDInNestedLast", firstLastPlan, func(p *AssignPlan) {
			sideLastAt(p, 0, 0).Sides[1][0].(*Eval).Result = 7
		}, "eval 2 has result ID 7; IDs must be dense"},
		{"SideAfterNestedLast", firstLastPlan, func(p *AssignPlan) {
			sideEvalAt(p, 0, 1).Result = 9
		}, "eval 3 has result ID 9; IDs must be dense"},
		{"MappedNodeInsideNestedLast", firstLastPlan, func(p *AssignPlan) {
			p.Commit[0].Outcome.Outcome = 2
		}, "commit references %t2, which sits inside first %t0"},
		{"MappedNestedLastItself", firstLastPlan, func(p *AssignPlan) {
			p.Commit[0].Outcome.Outcome = NoOutcome
		}, "commit references unknown outcome %t-1"},
		{"GateAsSide", firstLastPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[0] = []Node{&Gate{Cond: 1}}
		}, "side 1 of first %t0 is *pir.Gate, which is no eval, check or last"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.plan()
			Elaborate(p)
			tc.mutate(p)
			err := Validate(p, sameSpelling)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Plan §12: a first binds its outcome on a line of its own, with each side
// under a label beneath it, first and then fallback, and a failed read names
// what its failure does. A mapping names a transfer per side where the sides
// differ, and a release of what a failed side built carries that side's word.
func TestRenderFirst(t *testing.T) {
	p := firstPlan()
	Elaborate(p)
	want := `assign s
    source
        s = sarr[9] || h

    execute
        %t0 =
            first Str
                %t1 = eval Str sarr[9] [on-oob=fallback]
            fallback
                %t2 = eval Str h

    commit
        s = %t0
`
	if got := p.Render(false); got != want {
		t.Fatalf("concise render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	want = `assign s
    source
        s = sarr[9] || h

    execute
        %t0 =
            first Str
                %t1 = eval owned Str sarr[9] [on-oob=fallback]
            fallback
                %t2 = eval borrowed Str h

    commit
        s = %t0 [move %t1] [copy %t2]

    release
        drop s [replaced]
`
	if got := p.Render(true); got != want {
		t.Fatalf("expanded render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	chain := chainPlan()
	Elaborate(chain)
	if err := Validate(chain, sameSpelling); err != nil {
		t.Fatalf("chain plan rejected: %v", err)
	}
	want = `assign n, z, m
    source
        n, z, m = 5, sarr[9] || sarr[8] || sarr[7], 7

    execute
        %t0 = eval I64 5
        %t1 =
            first Str
                %t2 = eval owned Str sarr[9] [on-oob=fallback]
            fallback
                %t3 = eval owned Str sarr[8] [on-oob=fallback]
            fallback
                %t4 = eval owned Str sarr[7] [on-oob=skip]
        %t5 = eval I64 7

    commit
        n = %t0
        z = %t1 [move] [on-skip=zero]
        m = %t5
`
	if got := chain.Render(true); got != want {
		t.Fatalf("chain render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	// A side that is a last binds no outcome, so its head sits where the
	// outcome line would have gone and its own sides stay one level in from
	// it. A mapping names the node each side supplies the value from.
	nested := firstLastPlan()
	Elaborate(nested)
	if err := Validate(nested, sameSpelling); err != nil {
		t.Fatalf("plan with a last for a side rejected: %v", err)
	}
	want = `assign t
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

    release
        drop t [replaced]
`
	if got := nested.Render(true); got != want {
		t.Fatalf("nested last render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	// A failed read inside a last is resolved as the last's own failure is:
	// by the fallback after its side, or by a skip in the side none follows.
	// Each checked read splits out before its check and builds nothing on OOB.
	lasts := firstLastsPlan()
	Elaborate(lasts)
	if err := Validate(lasts, sameSpelling); err != nil {
		t.Fatalf("plan with a last for each side rejected: %v", err)
	}
	want = `assign s
    source
        s = sarr[9] > "a" && sarr[8] || sarr[7] > "b" && sarr[6]

    execute
        %t0 =
            first Str
                last Str
                    %t1 = eval owned Str sarr[9] [on-oob=fallback]
                    %t2 = check owned Str %t1 > "a"
                    drop %t2
                next
                    %t3 = eval owned Str sarr[8] [on-oob=fallback]
            fallback
                last Str
                    %t4 = eval owned Str sarr[7] [on-oob=skip]
                    %t5 = check owned Str %t4 > "b"
                    drop %t5
                next
                    %t6 = eval owned Str sarr[6] [on-oob=skip]

    commit
        s = %t0 [move] [on-skip=keep]

    release
        drop s [replaced]
`
	if got := lasts.Render(true); got != want {
		t.Fatalf("render of a last for each side mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §4, §14: what a first must be as a gate's condition and as a side of a
// last, broken on `s = sarr[9] > "a" || t > "b" u`, whose gate takes a first,
// on `x = (sarr[9] || MkStr(b) > "a") && 7`, whose last only tests one, and on
// `s = n > 0 && (sarr[9] > "a" || sarr[8] > "b")`, whose last ends in one.
func TestValidateNestedFirstRejects(t *testing.T) {
	str := testType("Str")
	cases := []struct {
		name    string
		plan    func() *AssignPlan
		mutate  func(*AssignPlan)
		wantErr string
	}{
		{"ConditionUnvalidated", firstGatePlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides = firstAt(p, 0).Sides[:1]
		}, "first %t0 has 1 sides and needs a fallback"},
		{"ConditionCannotFail", firstGatePlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[1] = []Node{&Eval{Result: 3, Expr: ident("t"), Slots: []Slot{borrowedSlot(str, "t")}}}
		}, "first %t0 cannot fail, so the gate that takes it would never reject"},
		{"TestedConditionNeverReleased", firstGatePlan, func(p *AssignPlan) { p.Tested = nil }, "owned outcome %t2 slot 0, which is only tested, is never released"},
		{"ValueIDRepeatsASide", firstGatePlan, func(p *AssignPlan) { p.Gate().Body[0].(*Eval).Result = 3 }, "eval 4 has result ID 3; IDs must be dense"},
		{"NestedFirstBindsOutcome", testedFirstPlan, func(p *AssignPlan) {
			lastFirstAt(p, 0, 0).Result = 1
		}, "the first in side 1 of last %t0 binds outcome %t1, and a side of a last binds none"},
		{"NestedFirstUnvalidated", testedFirstPlan, func(p *AssignPlan) {
			f := lastFirstAt(p, 0, 0)
			f.Sides = f.Sides[1:]
		}, "the first in side 1 of last %t0 has 1 sides and needs a fallback"},
		{"TestedFirstCannotFail", testedFirstPlan, func(p *AssignPlan) {
			lastFirstAt(p, 0, 0).Sides[1] = []Node{&Eval{Result: 2, Expr: ident("t"), Slots: []Slot{borrowedSlot(str, "t")}}}
		}, "the first in side 1 of last %t0 cannot fail, so the next after it would always run"},
		{"TestedSideEndsInEvalThatCannotFail", testedFirstPlan, func(p *AssignPlan) {
			lastFirstAt(p, 0, 0).Sides[1] = []Node{&Last{Result: NoOutcome, Types: []Type{NoValue{}}, Sides: [][]Node{
				{&Check{Result: 2, Expr: greater(call("MkStr", ident("b")), strLit("a")), Slots: []Slot{ownedSlot(str)}}},
				{&Eval{Result: 3, Expr: ident("t"), Slots: []Slot{borrowedSlot(str, "t")}}},
			}}}
			lastAt(p, 0).Sides[1][0].(*Eval).Result = 4
		}, "eval %t3 is only tested and cannot fail, so it decides nothing"},
		{"SideAfterNestedFirst", testedFirstPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[1][0].(*Eval).Result = 2
		}, "eval 3 has result ID 2; IDs must be dense"},
		{"TestedEvalNeverReleased", testedFirstPlan, func(p *AssignPlan) {
			p.Tested = p.Tested[1:]
		}, "owned outcome %t1 slot 0, which is only tested, is never released"},
		{"FinalFirstOfAnotherType", finalFirstPlan, func(p *AssignPlan) {
			lastAt(p, 0).Types = []Type{testType("I64")}
		}, "the first in side 2 of type Str does not fit last %t0 of type I64"},
		{"TransferPerSideOfFinalFirst", finalFirstPlan, func(p *AssignPlan) {
			p.Commit[0].Transfers = []Transfer{Move}
		}, "has 1 transfers for the 2 nodes that can supply it"},
		{"LastAsSideOfLast", finalFirstPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[1] = []Node{&Last{Result: NoOutcome, Types: []Type{str}}}
		}, "side 2 of last %t0 is *pir.Last, which is no check, eval or first"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.plan()
			Elaborate(p)
			tc.mutate(p)
			err := Validate(p, sameSpelling)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Plan §12: a gate takes a first's own outcome, and a first that is a side of
// a last binds none, as a last in a first does; one only tested has no value
// and prints no type. What resolves a failure is the nearest fallback that
// follows a side holding the node, however deep, and a release carries that
// word; what a node that is only tested built is dropped without one.
func TestRenderNestedFirst(t *testing.T) {
	gated := firstGatePlan()
	Elaborate(gated)
	want := `assign s
    source
        s = sarr[9] > "a" || t > "b" u

    execute
        %t0 =
            first
                %t1 = eval owned Str sarr[9] [on-oob=fallback]
                %t2 = check owned Str %t1 > "a"
                drop %t2
            fallback
                %t3 = check borrowed Str t > "b"
        gate %t0
            %t4 = eval borrowed Str u

    commit
        s = %t4 [copy] [on-skip=keep]

    release
        drop s [replaced]
`
	if got := gated.Render(true); got != want {
		t.Fatalf("gate render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	final := finalFirstPlan()
	Elaborate(final)
	want = `assign s
    source
        s = n > 0 && (sarr[9] > "a" || sarr[8] > "b")

    execute
        %t0 =
            last Str
                %t1 = check I64 n > 0
            next
                first Str
                    %t2 = eval owned Str sarr[9] [on-oob=fallback]
                    %t3 = check owned Str %t2 > "a"
                    drop %t3 [on-fallback]
                fallback
                    %t4 = eval owned Str sarr[8] [on-oob=skip]
                    %t5 = check owned Str %t4 > "b"
                    drop %t5 [on-skip]

    commit
        s = %t0 [move] [on-skip=keep]

    release
        drop s [replaced]
`
	if got := final.Render(true); got != want {
		t.Fatalf("final first render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	nested := nestedFirstPlan()
	Elaborate(nested)
	want = `assign s
    source
        s = n > 0 && (sarr[9] > "a" || sarr[8] > "b") || h

    execute
        %t0 =
            first Str
                last Str
                    %t1 = check I64 n > 0
                next
                    first Str
                        %t2 = eval owned Str sarr[9] [on-oob=fallback]
                        %t3 = check owned Str %t2 > "a"
                        drop %t3 [on-fallback]
                    fallback
                        %t4 = eval owned Str sarr[8] [on-oob=fallback]
                        %t5 = check owned Str %t4 > "b"
                        drop %t5 [on-fallback]
            fallback
                %t6 = eval borrowed Str h

    commit
        s = %t0 [move %t3] [move %t5] [copy %t6]

    release
        drop s [replaced]
`
	if got := nested.Render(true); got != want {
		t.Fatalf("nested render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	tested := testedFirstPlan()
	Elaborate(tested)
	want = `assign x
    source
        x = (sarr[9] || MkStr(b) > "a") && 7

    execute
        %t0 =
            last I64
                first
                    %t1 = eval owned Str sarr[9] [on-oob=fallback]
                    drop %t1
                fallback
                    %t2 = check owned Str MkStr(b) > "a"
                    drop %t2
            next
                %t3 = eval I64 7

    commit
        x = %t0 [on-skip=keep]
`
	if got := tested.Render(true); got != want {
		t.Fatalf("tested first render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §4, §9, §14: a gate's invariants, each broken on
// `s = sarr[1] > "m" sarr[9]`.
func TestValidateGateRejects(t *testing.T) {
	str := testType("Str")
	cases := []struct {
		name    string
		mutate  func(*AssignPlan)
		wantErr string
	}{
		{"TwoChecksBeforeGate", func(p *AssignPlan) {
			ch := &Check{Result: 0, Expr: greater(ident("t"), strLit("m")), Slots: []Slot{borrowedSlot(str, "t")}}
			p.Execute = []Node{ch, ch, p.Gate()}
		}, "gate follows 2 nodes and takes one condition"},
		{"NoConditionBeforeGate", func(p *AssignPlan) {
			p.Execute = []Node{unknownNode(0), p.Gate()}
		}, "gate follows pir.unknownNode, which is no condition"},
		{"GateEvalCannotFail", func(p *AssignPlan) {
			p.Execute = []Node{&Eval{Result: 0, Expr: ident("t"), Slots: []Slot{borrowedSlot(str, "t")}}, &Gate{Cond: 0, Body: p.Gate().Body}}
			p.Gate().Body[0].(*Eval).Result = 1
			p.Commit[0].Outcome.Outcome = 1
			p.Tested = nil
		}, "eval %t0 is only tested and cannot fail, so it decides nothing"},
		{"GateEvalUnvalidated", func(p *AssignPlan) {
			p.Execute = []Node{&Eval{Result: 0, Expr: read("sarr", 9), Slots: []Slot{ownedSlot(str)}}, &Gate{Cond: 0, Body: p.Gate().Body}}
		}, "eval %t0 holds a checked access and is not marked checked"},
		{"GateEvalSecondSlotNeverReleased", func(p *AssignPlan) {
			r9 := read("sarr", 9)
			p.Execute = []Node{
				&Eval{Result: 0, Expr: r9, Slots: []Slot{ownedSlot(str)}, Checked: true},
				&Eval{Result: 1, Expr: concat(call("PairStr", intLit(1), intLit(2)), r9), Slots: []Slot{ownedSlot(str), ownedSlot(str)}, Selections: []SelectionRef{{Expr: r9, Outcome: 0}}},
				&Gate{Cond: 1, Body: p.Gate().Body},
			}
			p.Read = []OutcomeRef{{Outcome: 0}}
			p.Tested = []OutcomeRef{{Outcome: 1, Slot: 0}}
		}, "owned outcome %t1 slot 1, which is only tested, is never released"},
		{"GateInsideGate", func(p *AssignPlan) { p.Gate().Body = []Node{&Gate{Cond: 1, Body: p.Gate().Body}} }, "unknown execute node *pir.Gate"},
		{"EmptyRegion", func(p *AssignPlan) { p.Gate().Body = nil }, "gate admits an empty region"},
		{"GateTakesAnotherOutcome", func(p *AssignPlan) { p.Gate().Cond = 2 }, "gate takes %t2 where its condition binds %t1"},
		{"SparseCheckID", func(p *AssignPlan) { p.Condition().(*Check).Result = 2 }, "check has result ID 2 where 1 is next; IDs must be dense"},
		{"ValueIDRepeatsCheck", func(p *AssignPlan) { p.Gate().Body[0].(*Eval).Result = 1 }, "eval 2 has result ID 1; IDs must be dense"},
		{"CheckWithNoSlots", func(p *AssignPlan) { p.Condition().(*Check).Slots = nil }, "check %t1 has no slots"},
		{"CheckSlotWithoutType", func(p *AssignPlan) { p.Condition().(*Check).Slots[0].Type = nil }, "check %t1 slot 0 has no type"},
		{"CheckUnsplitAccess", func(p *AssignPlan) {
			ch := p.Condition().(*Check)
			ch.Result, ch.Selections = 0, nil
			p.Execute = []Node{ch, &Gate{Cond: 0, Body: p.Gate().Body}}
		}, "check %t0 has 0 selections, and its expression holds 1"},
		{"MappedCheck", func(p *AssignPlan) { p.Commit[0].Outcome.Outcome = 1 }, "commit references unknown outcome %t1"},
		{"NoPolicyUnderGate", func(p *AssignPlan) {
			p.Gate().Body[0] = &Eval{Result: 2, Expr: ident("t"), Slots: []Slot{borrowedSlot(str, "t")}}
			p.Commit[0].OnSkip = NoSkipPolicy
		}, "target s = %t2 slot 0 has skip policy none; its outcome and target require keep"},
		{"TestedNeverReleased", func(p *AssignPlan) { p.Tested = nil }, "owned outcome %t1 slot 0, which is only tested, is never released"},
		{"TestedDroppedTwice", func(p *AssignPlan) { p.Tested = []OutcomeRef{{Outcome: 1}, {Outcome: 1}} }, "tested %t1 slot 0 dropped twice"},
		{"TestedDropOfBorrow", func(p *AssignPlan) {
			ch := &Check{Result: 0, Expr: greater(ident("x"), strLit("m")), Slots: []Slot{borrowedSlot(str, "x")}}
			p.Execute = []Node{ch, &Gate{Cond: 0, Body: p.Gate().Body}}
			p.Gate().Body[0].(*Eval).Result = 1
			p.Commit[0].Outcome.Outcome = 1
			p.Tested = []OutcomeRef{{Outcome: 0}}
		}, "drop of %t0 slot 0, which is not an owned outcome that is only tested"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := gatePlan()
			Elaborate(p)
			tc.mutate(p)
			err := Validate(p, sameSpelling)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Plan §12: a check binds its outcome like an eval, and the gate that takes
// it sits beneath with its region one level in. Each binding says what it
// holds where the gate rejects, and what the check built is released inline.
func TestRenderGate(t *testing.T) {
	p := gatePlan()
	Elaborate(p)
	want := `assign s
    source
        s = sarr[1] > "m" sarr[9]

    execute
        %t0 = eval Str sarr[1] [on-oob=skip]
        %t1 = check Str %t0 > "m"
        gate %t1
            %t2 = eval Str sarr[9] [on-oob=skip]

    commit
        s = %t2 [on-skip=keep]
`
	if got := p.Render(false); got != want {
		t.Fatalf("concise render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	want = `assign s
    source
        s = sarr[1] > "m" sarr[9]

    execute
        %t0 = eval owned Str sarr[1] [on-oob=skip]
        %t1 = check owned Str %t0 > "m"
        drop %t1
        gate %t1
            %t2 = eval owned Str sarr[9] [on-oob=skip]

    commit
        s = %t2 [move] [on-skip=keep]

    release
        drop s [replaced]
`
	if got := p.Render(true); got != want {
		t.Fatalf("expanded render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §4, §14: a last's invariants, each broken on a value last,
// `s = sarr[1] > "m" && sarr[9]`, or on a gate's.
func TestValidateLastRejects(t *testing.T) {
	str := testType("Str")
	cases := []struct {
		name    string
		plan    func() *AssignPlan
		mutate  func(*AssignPlan)
		wantErr string
	}{
		{"SparseID", lastValuePlan, func(p *AssignPlan) { lastAt(p, 0).Result = 1 }, "last has result ID 1 where 0 is next; IDs must be dense"},
		{"NoType", lastValuePlan, func(p *AssignPlan) { lastAt(p, 0).Types = nil }, "last %t0 has no type"},
		{"OneSide", lastValuePlan, func(p *AssignPlan) { lastAt(p, 0).Sides = lastAt(p, 0).Sides[1:] }, "last %t0 has 1 sides and needs a next"},
		{"TestedEvalCannotFail", lastValuePlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[0] = []Node{&Eval{Result: 1, Expr: ident("t"), Slots: []Slot{borrowedSlot(str, "t")}}}
			lastAt(p, 0).Sides[1][0].(*Eval).Result = 2
		}, "eval %t1 is only tested and cannot fail, so it decides nothing"},
		{"TestedEvalWithTwoSlots", lastValuePlan, func(p *AssignPlan) {
			r1 := read("sarr", 1)
			lastAt(p, 0).Sides[0] = []Node{
				&Eval{Result: 1, Expr: r1, Slots: []Slot{ownedSlot(str)}, Checked: true},
				&Eval{Result: 2, Expr: concat(call("PairStr", intLit(1), intLit(2)), r1), Slots: []Slot{ownedSlot(str), ownedSlot(str)}, Selections: []SelectionRef{{Expr: r1, Outcome: 1}}},
			}
		}, "side %t2 of last %t0 has 2 slots"},
		{"SideIsNoCheckEvalOrFirst", lastValuePlan, func(p *AssignPlan) { lastAt(p, 0).Sides[0] = []Node{&Gate{}} }, "side 1 of last %t0 is *pir.Gate, which is no check, eval or first"},
		{"FinalEvalUnvalidated", lastValuePlan, func(p *AssignPlan) { lastAt(p, 0).Sides[1][0].(*Eval).Checked = false }, "eval %t3 holds a checked access and is not marked checked"},
		{"FinalEvalWithTwoSlots", lastValuePlan, func(p *AssignPlan) {
			r9 := read("sarr", 9)
			lastAt(p, 0).Sides[1] = []Node{
				&Eval{Result: 3, Expr: r9, Slots: []Slot{ownedSlot(str)}, Checked: true},
				&Eval{Result: 4, Expr: concat(call("PairStr", intLit(1), intLit(2)), r9), Slots: []Slot{ownedSlot(str), ownedSlot(str)}, Selections: []SelectionRef{{Expr: r9, Outcome: 3}}},
			}
		}, "side %t4 of last %t0 has 2 slots"},
		{"FinalEvalOfAnotherType", lastValuePlan, func(p *AssignPlan) { lastAt(p, 0).Sides[1][0].(*Eval).Slots[0].Type = testType("I64") }, "side %t3 of type I64 does not fit last %t0 of type Str"},
		{"MappedSide", lastValuePlan, func(p *AssignPlan) { p.Commit[0].Outcome.Outcome = 3 }, "commit references %t3, which sits inside last %t0, whose outcome a mapping takes instead"},
		{"SlotOutOfRange", lastValuePlan, func(p *AssignPlan) { p.Commit[0].Outcome.Slot = 1 }, "commit references %t0 slot 1 out of range"},
		{"NoPolicy", lastValuePlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[1] = []Node{&Eval{Result: 3, Expr: ident("t"), Slots: []Slot{borrowedSlot(str, "t")}}}
			p.Commit[0].Transfers, p.Skipped = []Transfer{Copy}, nil
			p.Commit[0].OnSkip = NoSkipPolicy
		}, "target s = %t0 slot 0 has skip policy none; its outcome and target require keep"},
		{"TestedSideNeverReleased", lastValuePlan, func(p *AssignPlan) { p.Tested = nil }, "owned outcome %t2 slot 0, which is only tested, is never released"},
		{"ConditionEndsInEvalThatCannotFail", lastGatePlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[1] = []Node{&Eval{Result: 3, Expr: ident("t"), Slots: []Slot{borrowedSlot(str, "t")}}}
		}, "eval %t3 is only tested and cannot fail, so it decides nothing"},
		{"ConditionOfAnotherType", lastGatePlan, func(p *AssignPlan) { lastAt(p, 0).Types = []Type{testType("I64")} }, "side %t3 of type Str does not fit last %t0 of type I64"},
		{"ConditionUnvalidated", lastGatePlan, func(p *AssignPlan) { lastAt(p, 0).Sides = lastAt(p, 0).Sides[:1] }, "last %t0 has 1 sides and needs a next"},
		{"GateTakesASide", lastGatePlan, func(p *AssignPlan) { p.Gate().Cond = 3 }, "gate takes %t3 where its condition binds %t0"},
		{"ValueIDRepeatsASide", lastGatePlan, func(p *AssignPlan) { p.Gate().Body[0].(*Eval).Result = 3 }, "eval 4 has result ID 3; IDs must be dense"},
		{"TestedConditionNeverReleased", lastGatePlan, func(p *AssignPlan) { p.Tested = nil }, "owned outcome %t2 slot 0, which is only tested, is never released"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.plan()
			Elaborate(p)
			tc.mutate(p)
			err := Validate(p, sameSpelling)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Plan §12: a last prints as a first does, its sides in order under next. A
// gate takes the last's own outcome, which has no value, and a mapping takes
// one by one transfer, the final side's. Each side that was only tested is
// dropped inline.
func TestRenderLast(t *testing.T) {
	gated := lastGatePlan()
	Elaborate(gated)
	want := `assign s
    source
        s = sarr[1] > "m" && t > "a" u

    execute
        %t0 =
            last
                %t1 = eval Str sarr[1] [on-oob=skip]
                %t2 = check Str %t1 > "m"
            next
                %t3 = check Str t > "a"
        gate %t0
            %t4 = eval Str u

    commit
        s = %t4 [on-skip=keep]
`
	if got := gated.Render(false); got != want {
		t.Fatalf("concise gate render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	value := lastValuePlan()
	Elaborate(value)
	want = `assign s
    source
        s = sarr[1] > "m" && sarr[9]

    execute
        %t0 =
            last Str
                %t1 = eval owned Str sarr[1] [on-oob=skip]
                %t2 = check owned Str %t1 > "m"
                drop %t2
            next
                %t3 = eval owned Str sarr[9] [on-oob=skip]

    commit
        s = %t0 [move] [on-skip=keep]

    release
        drop s [replaced]
`
	if got := value.Render(true); got != want {
		t.Fatalf("expanded value render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §4, §14: a check a mapping takes is validated as a gate's is, and the
// mapping takes its one slot.
func TestValidateCheckRejects(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*AssignPlan)
		wantErr string
	}{
		{"CheckUnsplitAccess", func(p *AssignPlan) { p.Execute[0].(*Check).Expr = greater(read("sarr", 0), strLit("a")) }, "check %t0 has 0 selections, and its expression holds 1"},
		{"SlotOutOfRange", func(p *AssignPlan) { p.Commit[0].Outcome.Slot = 1 }, "commit references %t0 slot 1 out of range"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := checkPlan()
			Elaborate(p)
			tc.mutate(p)
			err := Validate(p, sameSpelling)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Plan §12: a check a mapping takes prints as a gate's does, and what it built
// is dropped inline where it skipped.
func TestRenderCheck(t *testing.T) {
	p := checkPlan()
	Elaborate(p)
	want := `assign s
    source
        s = MkStr(n) > "a"

    execute
        %t0 = check Str MkStr(n) > "a"

    commit
        s = %t0 [on-skip=keep]
`
	if got := p.Render(false); got != want {
		t.Fatalf("concise render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	want = `assign s
    source
        s = MkStr(n) > "a"

    execute
        %t0 = check owned Str MkStr(n) > "a"
        drop %t0 [on-skip]

    commit
        s = %t0 [move] [on-skip=keep]

    release
        drop s [replaced]
`
	if got := p.Render(true); got != want {
		t.Fatalf("expanded render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §3, §14.12: the invocation takes the outcomes in evaluation order,
// each exactly once. A print of literals alone has no evals and is valid.
func TestValidatePrint(t *testing.T) {
	if err := ValidatePrint(printPlan()); err != nil {
		t.Fatalf("valid print plan rejected: %v", err)
	}
	literals := &PrintPlan{
		Head: Head{Label: "print", Source: `"hello"`},
		Args: []PrintArg{{Literal: strLit("hello").(*ast.StringLiteral)}},
	}
	if err := ValidatePrint(literals); err != nil {
		t.Fatalf("print of a literal alone rejected: %v", err)
	}

	cases := []struct {
		name    string
		mutate  func(*PrintPlan)
		wantErr string
	}{
		{"NoSource", func(p *PrintPlan) { p.Source = "" }, "no source"},
		{"NoArguments", func(p *PrintPlan) { p.Args = nil }, "has no arguments"},
		{"SparseResultID", func(p *PrintPlan) { p.Evals[1].Result = 5 }, "dense"},
		{"OutOfOrder", func(p *PrintPlan) { p.Args[1].Outcome, p.Args[2].Outcome = 1, 0 }, "print takes %t1 where %t0 is next in evaluation order"},
		{"Unprinted", func(p *PrintPlan) { p.Args = p.Args[:2] }, "print takes 1 of 2 outcomes"},
		{"ExtraOutcome", func(p *PrintPlan) { p.Args = append(p.Args, PrintArg{Outcome: 2}) }, "print takes 3 of 2 outcomes"},
		{"MaySkip", func(p *PrintPlan) {
			p.Evals[0].Expr, p.Evals[0].Checked = read("arr", 0), true
			p.Evals[0].Slots[0] = elementSlot(testType("Str"), "arr")
		}, "print takes %t0, which may fail"},
		{"SlotWithNoValue", func(p *PrintPlan) { p.Evals[0].Slots[0].Type = NoValue{} }, "eval %t0 slot 0 has no value, and only a first or a last that is only tested has none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := printPlan()
			tc.mutate(p)
			err := ValidatePrint(p)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Plan §3, §12: a print plan has no commit. Its invocation closes the execute
// region, prints a literal as written and every slot of an outcome, and in
// the expanded view marks each owned slot it takes.
func TestRenderPrint(t *testing.T) {
	p := printPlan()
	want := `print
    source
        "x: -x", s, Pair(n)

    execute
        %t0 = eval Str s
        %t1 = eval I64, Str Pair(n)
        print "x: -x", %t0, %t1#0, %t1#1
`
	if got := p.Render(false); got != want {
		t.Fatalf("print render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	wantExpanded := `print
    source
        "x: -x", s, Pair(n)

    execute
        %t0 = eval borrowed Str s
        %t1 = eval I64, owned Str Pair(n)
        print "x: -x", %t0, %t1#0, %t1#1 [move]
`
	if got := p.Render(true); got != wantExpanded {
		t.Fatalf("print expanded render mismatch:\ngot:\n%s\nwant:\n%s", got, wantExpanded)
	}
}

// Plan §12: text form, concise view.
func TestRenderConcise(t *testing.T) {
	p := &AssignPlan{
		Head: Head{Label: "assign x, _", Source: "x, _ = 5, 7"},
		Execute: []Node{
			&Eval{Result: 0, Expr: intLit(5), Slots: []Slot{unmanagedSlot(testType("I64"))}},
			&Eval{Result: 1, Expr: intLit(7), Slots: []Slot{unmanagedSlot(testType("I64"))}},
		},
		Commit: []Mapping{
			{Target: local("x", testType("I64")), Outcome: OutcomeRef{Outcome: 0}},
			{Target: Target{Kind: DiscardTarget}, Outcome: OutcomeRef{Outcome: 1}},
		},
	}
	want := `assign x, _
    source
        x, _ = 5, 7

    execute
        %t0 = eval I64 5
        %t1 = eval I64 7

    commit
        x = %t0
        _ = %t1
`
	if got := p.Render(false); got != want {
		t.Fatalf("concise render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §12: a multi-output outcome is addressed per slot with a trailing
// numeric selector; the expanded view annotates each slot in order.
func TestRenderMultiOutput(t *testing.T) {
	p := &AssignPlan{
		Head: Head{Label: "assign a, b", Source: "a, b = Pair(x)"},
		Execute: []Node{
			&Eval{Result: 0, Expr: call("Pair", ident("x")), Slots: []Slot{unmanagedSlot(testType("I64")), ownedSlot(testType("Str"))}},
		},
		Commit: []Mapping{
			{Target: local("a", testType("I64")), Outcome: OutcomeRef{Outcome: 0, Slot: 0}},
			{Target: heapLocal("b", testType("Str")), Outcome: OutcomeRef{Outcome: 0, Slot: 1}},
		},
	}
	Elaborate(p)
	if err := Validate(p, sameSpelling); err != nil {
		t.Fatalf("multi-output plan rejected: %v", err)
	}
	want := `assign a, b
    source
        a, b = Pair(x)

    execute
        %t0 = eval I64, Str Pair(x)

    commit
        a = %t0#0
        b = %t0#1
`
	if got := p.Render(false); got != want {
		t.Fatalf("multi-output render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	wantExpanded := `assign a, b
    source
        a, b = Pair(x)

    execute
        %t0 = eval I64, owned Str Pair(x)

    commit
        a = %t0#0
        b = %t0#1 [move]

    release
        drop b [replaced]
`
	if got := p.Render(true); got != wantExpanded {
		t.Fatalf("multi-output expanded render mismatch:\ngot:\n%s\nwant:\n%s", got, wantExpanded)
	}
}

// Plan §6, §12: a function body's plan sits one level in, under the header
// its body opens with, and an output mapping is spelled `output`.
func TestRenderFunctionOutput(t *testing.T) {
	p := joinPlan()
	Elaborate(p)
	if got, want := FuncHeader(p.Func), "function Str = Join(Str, Str)\n"; got != want {
		t.Fatalf("function header mismatch: got %q, want %q", got, want)
	}

	want := `    assign res
        source
            res = a ⊕ b

        execute
            %t0 = eval Str a ⊕ b

        commit
            output res = %t0
`
	if got := p.Render(false); got != want {
		t.Fatalf("function output render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	wantExpanded := `    assign res
        source
            res = a ⊕ b

        execute
            %t0 = eval owned Str a ⊕ b

        commit
            output res = %t0 [move]

        release
            drop res [replaced]
`
	if got := p.Render(true); got != wantExpanded {
		t.Fatalf("function output expanded render mismatch:\ngot:\n%s\nwant:\n%s", got, wantExpanded)
	}
}

// Plan §12: the renderer rejects an unsupported node anywhere in the tree,
// not only at the root.
func TestRenderRejectsUnsupportedNode(t *testing.T) {
	person := &ast.StructLiteral{Token: token.Token{Type: token.IDENT, Literal: "Person"}, Row: []ast.Expression{intLit(1)}}
	tests := []struct {
		name string
		expr ast.Expression
		want string
	}{
		{"root", person, "pir: no renderer for *ast.StructLiteral"},
		{"under infix", &ast.InfixExpression{Left: ident("a"), Operator: "+", Right: person}, "pir: no renderer for *ast.StructLiteral"},
		{"two edges deep", &ast.InfixExpression{Left: ident("a"), Operator: "+", Right: &ast.PrefixExpression{Operator: "-", Right: person}}, "pir: no renderer for *ast.StructLiteral"},
		{"in an array cell", &ast.ArrayLiteral{Rows: [][]ast.Expression{{intLit(1), person}}}, "pir: no renderer for *ast.StructLiteral"},
		{"as a call argument", call("f", person), "pir: no renderer for *ast.StructLiteral"},
		{"as a read's index", &ast.ArrayRangeExpression{Array: ident("arr"), Range: person}, "pir: no renderer for *ast.StructLiteral"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := swapPlan()
			evalAt(p, 0).Expr = tt.expr
			if got := renderPanic(p); got != tt.want {
				t.Fatalf("panic = %v, want %v", got, tt.want)
			}
		})
	}
}

func renderPanic(p *AssignPlan) (v any) {
	defer func() { v = recover() }()
	p.Render(false)
	return nil
}

// Plan §12: the expanded view adds nothing to an unmanaged plan: an unmanaged
// slot carries no ownership word and an unmanaged store no transfer annotation.
func TestRenderExpanded(t *testing.T) {
	p := swapPlan()
	Elaborate(p)
	got := p.Render(true)
	want := `assign a, b
    source
        a, b = b, a

    execute
        %t0 = eval I64 b
        %t1 = eval I64 a

    commit
        a = %t0
        b = %t1
`
	if got != want {
		t.Fatalf("expanded render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §8, §17: copies are loud — a heap swap shows two transfers and no
// copy or release; an owned replacement shows the move, the discard's
// release, and the replaced value's release after the mappings.
func TestRenderExpandedOwnership(t *testing.T) {
	want := `assign a, b
    source
        a, b = b, a

    execute
        %t0 = eval borrowed Str b
        %t1 = eval borrowed Str a

    commit
        a = %t0 [move]
        b = %t1 [move]
`
	heapSwap := heapSwapPlan()
	Elaborate(heapSwap)
	if got := heapSwap.Render(true); got != want {
		t.Fatalf("heap swap render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	want = `assign x, _
    source
        x, _ = x ⊕ "!", "a" ⊕ "b"

    execute
        %t0 = eval owned Str x ⊕ "!"
        %t1 = eval owned Str "a" ⊕ "b"

    commit
        x = %t0 [move]
        _ = %t1

    release
        drop %t1
        drop x [replaced]
`
	replace := replacePlan()
	Elaborate(replace)
	if got := replace.Render(true); got != want {
		t.Fatalf("replace render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	// The concise view omits every derived decision.
	want = `assign x, _
    source
        x, _ = x ⊕ "!", "a" ⊕ "b"

    execute
        %t0 = eval Str x ⊕ "!"
        %t1 = eval Str "a" ⊕ "b"

    commit
        x = %t0
        _ = %t1
`
	if got := replace.Render(false); got != want {
		t.Fatalf("replace concise render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §9, §12: an eval that may skip names its out-of-bounds scope, each
// binding it maps to says what it holds on a skip, in both views, and the
// expanded view lists the releases in the order they run.
func TestRenderSkip(t *testing.T) {
	p := skipPlan()
	Elaborate(p)
	want := `assign kept, fresh, _
    source
        kept, fresh, _ = sarr[9], sarr[0], sarr[1]

    execute
        %t0 = eval Str sarr[9] [on-oob=skip]
        %t1 = eval Str sarr[0] [on-oob=skip]
        %t2 = eval Str sarr[1] [on-oob=skip]

    commit
        kept = %t0 [on-skip=keep]
        fresh = %t1 [on-skip=zero]
        _ = %t2
`
	if got := p.Render(false); got != want {
		t.Fatalf("concise render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	want = `assign kept, fresh, _
    source
        kept, fresh, _ = sarr[9], sarr[0], sarr[1]

    execute
        %t0 = eval owned Str sarr[9] [on-oob=skip]
        %t1 = eval owned Str sarr[0] [on-oob=skip]
        %t2 = eval owned Str sarr[1] [on-oob=skip]

    commit
        kept = %t0 [move] [on-skip=keep]
        fresh = %t1 [move] [on-skip=zero]
        _ = %t2

    release
        drop %t2
        drop kept [replaced]
`
	if got := p.Render(true); got != want {
		t.Fatalf("expanded render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §12: a plan's source prints as the lines it was given, one level in,
// so a literal that spans lines reads as it is laid out. Every character a reader
// could not otherwise see is escaped, a line of spaces keeps its own
// indentation at either level, and only an empty line stays bare, since those
// separate a plan's sections.
func TestRenderSource(t *testing.T) {
	cases := []struct {
		name   string
		source string
		fn     string
		want   string
	}{
		{"OneLine", "a, b = b, a", "", "        a, b = b, a"},
		{"Lines", "m = [\n  1 2\n  3 4\n]", "", "        m = [\n          1 2\n          3 4\n        ]"},
		{"EmptyLine", "s = \"a\n\nb\"", "", "        s = \"a\n\n        b\""},
		{"SpaceOnlyLine", "s = \"a\n \nb\"", "", "        s = \"a\n         \n        b\""},
		{"TabOnlyLine", "s = \"a\n\t\nb\"", "", "        s = \"a\n        \\t\n        b\""},
		{"Controls", "s = \"a\x01b\x7fc\td\"", "", "        s = \"a\\x01b\\x7fc\\td\""},
		{"Invisible", "s = \"x\u200by\"", "", "        s = \"x\\u200by\""},
		{"QuoteAndBackslash", `s = "a\"b\\c"`, "", "        s = \"a\\\"b\\\\c\""},
		{"CRLFIsOneBreak", "s = \"a\r\nb\"", "", "        s = \"a\n        b\""},
		{"CRIsOneBreak", "s = \"a\rb\"", "", "        s = \"a\n        b\""},
		{"LinesInFunctionBody", "m = [\n  1 2\n]", "I64 = F(I64)", "            m = [\n              1 2\n            ]"},
		{"EmptyLineInFunctionBody", "s = \"a\n\nb\"", "I64 = F(I64)", "            s = \"a\n\n            b\""},
		{"SpaceOnlyLineInFunctionBody", "s = \"a\n \nb\"", "I64 = F(I64)", "            s = \"a\n             \n            b\""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := swapPlan()
			p.Source = tc.source
			p.Func = tc.fn
			head := "assign a, b\n    source\n"
			if tc.fn != "" {
				head = "    assign a, b\n        source\n"
			}
			got := p.Render(false)
			if want := head + tc.want + "\n\n"; !strings.HasPrefix(got, want) {
				t.Fatalf("source mismatch:\ngot:\n%q\nwant prefix:\n%q", got, want)
			}
		})
	}
}

// Plan §12: control characters and Unicode line breaks inside string
// literals never break the one-operation-per-line format, at the root or
// nested under an operator; ordinary non-ASCII stays raw. A terminator the
// file spells CR is one line break, so it renders as the escape a source
// asks for with `\r` does not.
func TestRenderEscapesControls(t *testing.T) {
	multi := strLit("a\nb\tc\rd\x01e\x7f")
	cases := []struct {
		expr ast.Expression
		want string
	}{
		{multi, `%t0 = eval Str "a\nb\tc\nd\x01e\x7f"`},
		{concat(multi, strLit("z")), `%t0 = eval Str "a\nb\tc\nd\x01e\x7f" ⊕ "z"`},
		{strLit("a\r\nb"), `%t0 = eval Str "a\nb"`},
		{strLit(`a\rb`), `%t0 = eval Str "a\rb"`},
		{strLit("π\u0085x\u2028y\u2029z\u009f"), `%t0 = eval Str "π\u0085x\u2028y\u2029z\u009f"`},
		{strLit("x\u200by\U000e0001z"), `%t0 = eval Str "x\u200by\U000e0001z"`},
	}
	for _, tc := range cases {
		p := swapPlan()
		p.Execute = p.Execute[:1]
		evalAt(p, 0).Expr = tc.expr
		evalAt(p, 0).Slots[0].Type = testType("Str")
		p.Commit = p.Commit[:1]
		got := p.Render(false)
		if !strings.Contains(got, "        "+tc.want+"\n") || strings.Count(got, "\n") != 9 {
			t.Fatalf("render mismatch:\n%s", got)
		}
	}
}

// Plan §12: a slot's ownership prints before its own type, so two layouts
// over identical displayed types render differently, and a borrow whose
// operand is not its owner's name names the owner.
func TestRenderMultiSlotOwnershipPositions(t *testing.T) {
	str := testType("Str")
	first := renderDiscardedPair(t, []Slot{unmanagedSlot(str), elementSlot(str, "x")})
	second := renderDiscardedPair(t, []Slot{elementSlot(str, "x"), unmanagedSlot(str)})
	if !strings.Contains(first, "eval Str, borrowed Str x.pair\n") {
		t.Fatalf("first layout lost its positions:\n%s", first)
	}
	if !strings.Contains(second, "eval borrowed Str, Str x.pair\n") {
		t.Fatalf("second layout lost its positions:\n%s", second)
	}
	if first == second {
		t.Fatal("swapped ownership layouts rendered identically")
	}
}

// renderDiscardedPair renders `_, _ = x.pair` with the given two-slot ownership
// layout in the expanded view.
func renderDiscardedPair(t *testing.T, slots []Slot) string {
	t.Helper()
	p := &AssignPlan{
		Head:    Head{Label: "assign _, _", Source: "_, _ = x.pair"},
		Execute: []Node{&Eval{Result: 0, Expr: &ast.DotExpression{Left: ident("x"), Field: "pair"}, Slots: slots}},
		Commit: []Mapping{
			{Target: Target{Kind: DiscardTarget}, Outcome: OutcomeRef{Outcome: 0, Slot: 0}},
			{Target: Target{Kind: DiscardTarget}, Outcome: OutcomeRef{Outcome: 0, Slot: 1}},
		},
	}
	Elaborate(p)
	if err := Validate(p, sameSpelling); err != nil {
		t.Fatalf("plan rejected: %v", err)
	}
	return p.Render(true)
}

// Plan §4, §14: the slots a side of a selection has, and the align and the
// all that repeat or fold them, each rule broken on one of the plans of
// several slots.
func TestValidateSlotsRejects(t *testing.T) {
	i64, f64 := testType("I64"), testType("F64")
	cases := []struct {
		name    string
		plan    func() *AssignPlan
		mutate  func(*AssignPlan)
		wantErr string
	}{
		{"SideOfAnotherCount", alignFirstPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[0][0].(*Check).Slots = i64Slots(3)
		}, "side %t1 of first %t0 has 3 slots, and the first has 2"},
		{"OneSlotSideWithoutAlign", alignFirstPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[1] = firstAt(p, 0).Sides[1][:1]
		}, "side %t2 of first %t0 has 1 slots, and the first has 2"},
		{"AlignOfOneType", alignFirstPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[1][1].(*Align).Types = []Type{i64}
		}, "align %t3 has 1 types, and repeats a slot over several"},
		{"AlignOverSeveralSlots", alignFirstPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[1][0].(*Eval).Slots = i64Slots(2)
		}, "align %t3 repeats %t2, which has 2 slots"},
		{"AlignNamesAnotherNode", alignFirstPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[1][1].(*Align).Source = 1
		}, "align %t3 names %t1, and the node before it binds %t2"},
		{"AlignBeforeItsSource", alignFirstPlan, func(p *AssignPlan) {
			side := firstAt(p, 0).Sides[1]
			side[0], side[1] = side[1], side[0]
		}, "side %t3 of first %t0 holds 2 nodes, and only an align, an all, a check or an eval names a node before it"},
		{"AlignOfAnotherType", alignFirstPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[1][1].(*Align).Types = []Type{f64, f64}
		}, "align %t3 of type F64, F64 does not fit %t2 of type I64"},
		{"AlignIDOutOfOrder", alignFirstPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[1][1].(*Align).Result = 5
		}, "align has result ID 5 where 3 is next"},
		{"AllInFirst", alignFirstPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[0] = append(firstAt(p, 0).Sides[0], &All{Result: 2, Source: 1})
		}, "side %t1 of first %t0 ends with an all, and only a side before a next in the last a gate takes folds"},
		{"MappedSlotOutOfRange", alignFirstPlan, func(p *AssignPlan) { p.Commit[1].Outcome.Slot = 2 }, "commit references %t0 slot 2 out of range"},
		{"AlignOnTestedSide", alignLastPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[0] = []Node{
				&Check{Result: 1, Expr: greater(ident("a"), intLit(2)), Slots: i64Slots(1)},
				&Align{Result: 2, Types: []Type{i64, i64}, Source: 1},
			}
		}, "side %t1 of last %t0 ends with an align, and only a side that pairs repeats a slot"},
		{"AlignOnSideOfFirstWithNoValue", alignFirstPlan, func(p *AssignPlan) {
			firstAt(p, 0).Types = []Type{NoValue{}, NoValue{}}
		}, "side %t2 of first %t0 ends with an align, and only a side that pairs repeats a slot"},
		{"AlignOnFinalSideOfLastWithNoValue", alignLastPlan, func(p *AssignPlan) {
			lastAt(p, 0).Types = []Type{NoValue{}, NoValue{}}
		}, "side %t2 of last %t0 ends with an align, and only a side that pairs repeats a slot"},
		{"MappedSlotWithNoValue", alignLastPlan, func(p *AssignPlan) {
			l := lastAt(p, 0)
			l.Types = []Type{NoValue{}, NoValue{}}
			l.Sides[1] = l.Sides[1][:1]
		}, "last %t0 has no value in slot 0, and the commit takes its value"},
		{"ValueSideWithNoValue", finalFirstPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[1][0].(*First).Types = []Type{NoValue{}}
		}, "the first in side 2 of last %t0 has no value in slot 0, and the last takes its value"},
		{"AlignOfNoValue", alignedFirstPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[1][0].(*First).Types = []Type{NoValue{}}
		}, "the first in side 2 of last %t0 has no value in slot 0, and the last takes its value"},
		{"AlignTypeWithNoValue", alignFirstPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[1][1].(*Align).Types = []Type{NoValue{}, i64}
		}, "align %t3 has a slot with no value, and repeats a value"},
		{"GateTakesSelectionWithValue", lastGatePlan, func(p *AssignPlan) {
			lastAt(p, 0).Types = []Type{testType("Str")}
		}, "last %t0 has a value in slot 0, and the gate only tests it"},
		{"TestedSelectionWithValueInLaterSlot", gateListPlan, func(p *AssignPlan) {
			lastAt(p, 0).Types = []Type{NoValue{}, NoValue{}, i64}
		}, "last %t0 has a value in slot 2, and the gate only tests it"},
		{"TestedSideWithValue", testedFirstPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[0][0].(*First).Types = []Type{testType("Str")}
		}, "the first in side 1 of last %t0 has a value in slot 0, and the last only tests it"},
		{"FirstWiderThanItsSides", firstGatePlan, func(p *AssignPlan) {
			firstAt(p, 0).Types = []Type{NoValue{}, NoValue{}}
		}, "first %t0 has 2 slots, and its widest side has 1"},
		{"LastWiderThanItsSides", lastGatePlan, func(p *AssignPlan) {
			lastAt(p, 0).Types = []Type{NoValue{}, NoValue{}}
		}, "last %t0 has 2 slots, and its widest side has 1"},
		{"AllInValueLast", alignLastPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[0] = append(lastAt(p, 0).Sides[0], &All{Result: 2, Source: 1})
		}, "side %t1 of last %t0 ends with an all, and only a side before a next in the last a gate takes folds"},
		{"TestedSideOfAnotherCount", alignLastPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[0][0].(*Check).Slots = i64Slots(3)
		}, "side %t1 of last %t0 has 3 slots, and the last has 2"},
		{"BareSideBeforeNext", gateListPlan, func(p *AssignPlan) {
			l := lastAt(p, 0)
			l.Sides[0] = l.Sides[0][:1]
			l.Sides[1][0].(*Check).Result = 2
			p.Gate().Body[0].(*Eval).Result = 3
			p.Commit[0].Outcome.Outcome = 3
		}, "side %t1 of last %t0 has 2 slots before a next, and no all folds them into one bit"},
		{"BareSideOfTheFinalCountBeforeNext", gateListPlan, func(p *AssignPlan) {
			l := lastAt(p, 0)
			l.Types = []Type{i64, i64}
			l.Sides = [][]Node{l.Sides[0][:1], {&Check{Result: 2, Expr: greater(tuple("Pair", 1, 2), tuple("Pair", 0, 5)), Slots: i64Slots(2)}}}
			p.Gate().Body[0].(*Eval).Result = 3
			p.Commit[0].Outcome.Outcome = 3
		}, "side %t1 of last %t0 has 2 slots before a next, and no all folds them into one bit"},
		{"AllOverOneSlot", gateListPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[0][0].(*Check).Slots = i64Slots(1)
		}, "all %t2 folds %t1, which has 1 slot, already one bit"},
		{"AllOverSourceThatCannotFail", gateListPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[0][0] = &Eval{Result: 1, Expr: tuple("Pair", 1, 2), Slots: i64Slots(2)}
		}, "all %t2 folds %t1, which cannot fail, so the next after it would always run"},
		{"AllNamesAnotherNode", gateListPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[0][1].(*All).Source = 0
		}, "all %t2 names %t0, and the node before it binds %t1"},
		{"NamedFirstBindsNone", alignedFirstPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[1][0].(*First).Result = NoOutcome
		}, "the first in side 2 of last %t0 binds no outcome, and the node after it names it"},
		{"UnneededSlotNeverReleased", unneededPlan, func(p *AssignPlan) {
			p.Unneeded = p.Unneeded[:1]
		}, "owned outcome %t2 slot 1 is never released where its node built it and it was not needed"},
		{"UnneededDropOfCheckedSlot", unneededPlan, func(p *AssignPlan) {
			p.Unneeded = append(p.Unneeded, OutcomeRef{Outcome: 1})
		}, "unneeded drop of %t1 slot 0, which is not an owned slot a binding takes that its node builds with others it may need"},
		{"UnneededDroppedTwice", unneededPlan, func(p *AssignPlan) {
			p.Unneeded = append(p.Unneeded, OutcomeRef{Outcome: 2})
		}, "unneeded %t2 slot 0 dropped twice"},
		{"SkipDropOfAnotherSlot", unneededPlan, func(p *AssignPlan) {
			p.Skipped = append(p.Skipped, OutcomeRef{Outcome: 1, Slot: 2})
		}, "skip-path drop of %t1 slot 2"},
		{"StoreBesideCopy", storeBesideCopyPlan, func(*AssignPlan) {},
			"target x stores from one source and takes heap from another"},
		{"StoreBesideMove", storeBesideMovePlan, func(*AssignPlan) {},
			"target x stores from one source and takes heap from another"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.plan()
			Elaborate(p)
			tc.mutate(p)
			err := Validate(p, sameSpelling)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// Plan §14: an owned slot has one consumer, broken on `x, y`, `x, _` and
// `_, x = Pair(5, 7) > Pair(9, 2) && MkStr(7)`, whose align repeats one owned
// string to both mappings.
func TestValidateOneConsumerRejects(t *testing.T) {
	const wantErr = "owned outcome %t2 slot 0 feeds a second mapping, and an owned value has one consumer"
	str := testType("Str")
	x := Mapping{Target: heapLocal("x", str), OnSkip: KeepOnSkip}
	y := Mapping{Target: heapLocal("y", str), OnSkip: KeepOnSkip}
	discard := Mapping{Target: Target{Kind: DiscardTarget}}
	cases := []struct {
		name          string
		targets       string
		first, second Mapping
	}{
		{"BoundTwice", "x, y", x, y},
		{"BoundAndDiscarded", "x, _", x, discard},
		{"DiscardedAndBound", "_, x", discard, x},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := ownedAlignPlan(tc.targets, tc.first, tc.second)
			Elaborate(p)
			err := Validate(p, sameSpelling)
			if err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Fatalf("expected error containing %q, got %v", wantErr, err)
			}
		})
	}
}

// Plan §12: a check, a first and a last list their slots' types, a mapping
// selects one slot of an outcome of several, an align repeats the node before
// it with no ownership word, and an all folds one with no type. A release
// names the slot it frees, and one built where no slot needed it says so.
func TestRenderSlots(t *testing.T) {
	var want string
	alignFirst := alignFirstPlan()
	Elaborate(alignFirst)
	want = `assign x, y
    source
        x, y = Pair(1, 2) > Pair(0, 5) || G(7)

    execute
        %t0 =
            first I64, I64
                %t1 = check I64, I64 Pair(1, 2) > Pair(0, 5)
            fallback
                %t2 = eval I64 G(7)
                %t3 = align I64, I64 %t2

    commit
        x = %t0#0
        y = %t0#1
`
	if got := alignFirst.Render(true); got != want {
		t.Fatalf("render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	gateList := gateListPlan()
	Elaborate(gateList)
	want = `assign h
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
`
	if got := gateList.Render(false); got != want {
		t.Fatalf("render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	unneeded := unneededPlan()
	Elaborate(unneeded)
	want = `assign hoA, hoB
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
`
	if got := unneeded.Render(true); got != want {
		t.Fatalf("render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §4, §14: an eval or a check finds its selections just before it, in the
// order they run, each a node that evaluates the ||, the comparison or the
// checked read it names; each condition it reads supplies unmanaged slots, one
// or its reader's count, and a reader of one holds no heap value.
func TestValidateSelectionsRejects(t *testing.T) {
	i64, str := testType("I64"), testType("Str")
	cases := []struct {
		name    string
		plan    func() *AssignPlan
		mutate  func(*AssignPlan)
		wantErr string
	}{
		{"MoreSelectionsThanPrecede", checkSelectionGatePlan, func(p *AssignPlan) { p.Execute = p.Execute[1:] },
			"check %t3 has 1 selections, and 0 nodes precede it"},
		{"EvalOfAnOr", operatorPlan, func(p *AssignPlan) {
			ev := evalAt(p, 4)
			p.Execute[3] = &Eval{Result: 3, Expr: ev.Selections[3].Expr, Slots: i64Slots(1)}
			ev.Result = 4
			p.Commit[0].Outcome.Outcome = 4
		}, "eval %t3 evaluates ((a > 9) || 4), a condition, which plans as another node"},
		{"SelectionOfAnotherOutcome", checkSelectionPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[1][1].(*Check).Selections[0].Outcome = 3
		}, "check %t6 names %t3, and the first in its place binds %t2"},
		{"SelectionWithNoValue", checkSelectionGatePlan, func(p *AssignPlan) {
			firstAt(p, 0).Types = []Type{NoValue{}}
		}, "first %t0 has no value in slot 0, and check %t3 takes its value"},
		{"TestedSelectionWithValue", checkSelectionGatePlan, func(p *AssignPlan) {
			ch := p.Execute[1].(*Check)
			or := ch.Selections[0].Expr.(*ast.InfixExpression)
			or.Right = greater(ident("b"), intLit(4))
			firstAt(p, 0).Sides[1] = []Node{&Check{Result: 2, Expr: or.Right.(*ast.InfixExpression), Slots: i64Slots(1)}}
			ch.Expr = greater(logicalAnd(or, intLit(5)), intLit(3))
			ch.Selections[0].Tested = true
		}, "first %t0 has a value in slot 0, and check %t3 only tests it"},
		{"SelectionBindsNone", checkSelectionPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[1][0].(*First).Result = NoOutcome
		}, "first has result ID -1 where 2 is next"},
		{"SelectionIsAnAlign", checkSelectionGatePlan, func(p *AssignPlan) {
			p.Execute[0] = &Align{Result: 1, Types: []Type{i64, i64}}
		}, "*pir.Align in selection position is no first, check, or eval"},
		{"ReaderListedTwice", checkSelectionGatePlan, func(p *AssignPlan) {
			p.Execute = append(p.Execute, p.Execute[1])
		}, "*pir.Gate in selection position is no first, check, or eval"},
		{"SelectionSuppliesHeap", checkSelectionTestedPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[1][0].(*Eval).Slots = []Slot{ownedSlot(i64)}
		}, "first %t0, a selection, takes %t3 slot 0, which is not unmanaged, and check %t4 releases nothing of it"},
		{"CheckSuppliesHeap", operatorPlan, func(p *AssignPlan) {
			p.Execute[0].(*Check).Slots = []Slot{ownedSlot(i64)}
			Elaborate(p)
		}, "check %t0, a selection, takes %t0 slot 0, which is not unmanaged, and eval %t6 releases nothing of it"},
		{"NoSelectionForItsOperandsOr", checkSelectionGatePlan, func(p *AssignPlan) {
			ch := p.Execute[1].(*Check)
			ch.Result, ch.Selections = 0, nil
			p.Execute = []Node{ch}
			p.Commit[0].Outcome.Outcome = 0
		}, "check %t0 has 0 selections, and its expression holds 1"},
		{"SelectionOfAnotherOperand", checkSelectionPlan, func(p *AssignPlan) {
			lastAt(p, 0).Sides[1][1].(*Check).Selections[0].Expr = greater(tuple("Pair", 1, 2), tuple("Pair", 0, 5))
		}, "check %t6 names %t2 for (Pair(1, 2) > Pair(0, 5)), where ((Pair(1, 2) > Pair(0, 5)) || G(7)) is the next selection its expression holds"},
		{"EvalOfAComparison", operatorPlan, func(p *AssignPlan) {
			p.Execute[0] = &Eval{Result: 0, Expr: p.Execute[0].(*Check).Expr, Slots: i64Slots(1)}
		}, "eval %t0 evaluates (n > 1), a condition, which plans as another node"},
		{"CheckOfAnOr", checkAndPlan, func(p *AssignPlan) {
			ch := p.Execute[2].(*Check)
			p.Execute[1] = &Check{Result: 1, Expr: ch.Selections[1].Expr.(*ast.InfixExpression), Slots: i64Slots(1)}
			ch.Result = 2
			p.Commit[0].Outcome.Outcome = 2
		}, "check %t1 evaluates ((1 > 9) || Loud(2)), which is no comparison"},
		{"CheckOfAnotherComparison", checkAndPlan, func(p *AssignPlan) {
			p.Execute[0].(*Check).Expr = greater(call("MkStr", intLit(2)), strLit("a"))
		}, `check %t4 names check %t0 for (MkStr(1) > "a"), which it does not evaluate`},
		{"FirstOfOtherSides", operatorPlan, func(p *AssignPlan) {
			sideEvalAt(p, 3, 1).Expr = intLit(5)
		}, "eval %t6 names first %t3 for ((a > 9) || 4), which it does not evaluate"},
		{"FirstOfAnotherLast", checkSelectionTestedPlan, func(p *AssignPlan) {
			sideLastAt(p, 0, 0).Sides[1][0].(*Eval).Expr = intLit(6)
		}, `check %t4 names first %t0 for (((MkStr(1) > "a") && 5) || 7), which it does not evaluate`},
		{"TestedSideUnmarked", checkAndPlan, func(p *AssignPlan) {
			p.Execute[2].(*Check).Selections[0].Tested = false
		}, `check %t4 only tests %t0, (MkStr(1) > "a"), which does not say so`},
		{"EvalMarksItsRead", divideTwoReadsPlan, func(p *AssignPlan) {
			p.Execute[2].(*Eval).Selections[0].Tested = true
		}, "eval %t2 says it only tests %t0, a[i], no side before an &&'s final one"},
		{"MapsASelection", checkSelectionTestedPlan, func(p *AssignPlan) {
			p.Commit[0].Outcome.Outcome = 0
		}, "commit references unknown outcome %t0"},
		{"SelectionUnderAComparison", checkSelectionGatePlan, func(p *AssignPlan) {
			or := p.Execute[1].(*Check).Selections[0].Expr
			p.Execute[1].(*Check).Expr = greater(plus(greater(ident("b"), or), intLit(1)), intLit(3))
		}, "check %t3 names %t0 for ((a > 9) || 4), where (b > ((a > 9) || 4)) is the next selection its expression holds"},
		{"SelectionOfAnotherCount", checkSelectionPlan, func(p *AssignPlan) {
			f := lastAt(p, 0).Sides[1][0].(*First)
			f.Types = []Type{i64, i64, i64}
			f.Sides[0][0].(*Check).Slots = i64Slots(3)
			f.Sides[1][1].(*Align).Types = f.Types
		}, "check %t6 names %t2 of 3 slots, and has 2"},
		{"CheckWithSelectionHoldsHeap", checkSelectionGatePlan, func(p *AssignPlan) {
			p.Execute[1].(*Check).Slots = []Slot{ownedSlot(str)}
			Elaborate(p)
		}, "check %t3 holds a condition below its operators and its slot 0 is not unmanaged"},
		{"CheckWithAndHoldsHeap", checkPlan, func(p *AssignPlan) {
			ch := p.Execute[0].(*Check)
			ch.Expr = greater(ch.Expr.Left, logicalAnd(plus(ident("n"), intLit(1)), ch.Expr.Right))
		}, "check %t0 holds a condition below its operators and its slot 0 is not unmanaged"},
		{"EvalWithComparisonHoldsHeap", operatorPlan, func(p *AssignPlan) {
			plain := p.Execute[0].(*Check)
			p.Execute = []Node{plain, &Eval{Result: 1, Expr: plus(ident("d"), plain.Expr), Slots: []Slot{ownedSlot(str)}, Selections: []SelectionRef{{Expr: plain.Expr, Outcome: 0}}}}
			p.Commit = []Mapping{{Target: heapLocal("x", str), Outcome: OutcomeRef{Outcome: 1}, OnSkip: KeepOnSkip}}
			Elaborate(p)
		}, "eval %t1 holds a condition below its operators and its slot 0 is not unmanaged"},
		{"EvalKeepsAReadInACall", operatorPlan, func(p *AssignPlan) {
			ev := evalAt(p, 4)
			ev.Expr = plus(ev.Expr, call("Loud", read("d", 1)))
		}, "eval %t6 holds an un-split checked access"},
		{"CheckKeepsAReadInACall", nestedReadCheckPlan, func(p *AssignPlan) {
			ch := p.Execute[2].(*Check)
			ch.Expr = greater(ch.Expr.Left, logicalAnd(plus(ident("n"), intLit(1)), call("Loud", read("d", 1))))
		}, "check %t2 holds an un-split checked access"},
		{"SwappedTwoReadsInEval", divideTwoReadsPlan, func(p *AssignPlan) {
			ev := p.Execute[2].(*Eval)
			ev.Selections[0].Outcome, ev.Selections[1].Outcome = 1, 0
		}, "eval %t2 names %t1, and the eval in its place binds %t0"},
		{"SwappedTwoReadsSameIDsInEval", divideTwoReadsPlan, func(p *AssignPlan) {
			// Swaps which eval computes a[i] vs b[j] while keeping IDs dense
			// and types/widths identical: caught by exact AST occurrence check.
			ev0, ev1 := p.Execute[0].(*Eval), p.Execute[1].(*Eval)
			ev0.Expr, ev1.Expr = ev1.Expr, ev0.Expr
		}, "eval %t2 names eval %t0 for a[i], which it does not evaluate"},
		{"BorrowThroughOwnedRow", mixedNestedReadsPlan, func(p *AssignPlan) {
			evalAt(p, 3).Slots = []Slot{elementSlot(str, "mat")}
		}, "eval %t3 borrows from mat through %t1, which is not borrowed"},
		{"NestedReadBoundToInnerInCheck", nestedReadCheckPlan, func(p *AssignPlan) {
			// Points the check at inner b[i] (%t0) instead of outer a[b[i]] (%t1)
			// by dropping outer's selection and swapping them.
			inner := p.Execute[0].(*Eval)
			outer := p.Execute[1].(*Eval)
			ch := p.Execute[2].(*Check)
			outer.Selections = nil
			ch.Selections[0].Outcome = inner.Result
			p.Execute = []Node{inner, ch}
			ch.Result = 1
			p.Commit[0].Outcome.Outcome = 1
		}, "check %t1 names eval %t0 for a[b[i]], which it does not evaluate"},
		{"NoSelectionForItsOr", operatorFallbackPlan, func(p *AssignPlan) {
			ev := evalAt(p, 1)
			ev.Result, ev.Selections = 0, nil
			p.Execute = []Node{ev}
			p.Commit[0].Outcome.Outcome = 0
		}, "eval %t0 has 0 selections, and its expression holds 1"},
		{"CheckedReadOfTwoSlots", divideTwoReadsPlan, func(p *AssignPlan) {
			ev := p.Execute[0].(*Eval)
			ev.Slots = i64Slots(2)
			p.Execute = []Node{ev}
			p.Commit = []Mapping{
				{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 0}, OnSkip: KeepOnSkip, Transfers: []Transfer{Store}},
				{Target: local("y", i64), Outcome: OutcomeRef{Outcome: 0, Slot: 1}, OnSkip: KeepOnSkip, Transfers: []Transfer{Store}},
			}
		}, "eval %t0 has 2 slots, and a checked read has 1"},
		{"SkipsEvalThatCannotFail", operatorFallbackPlan, func(p *AssignPlan) {
			p.Commit[0].OnSkip = KeepOnSkip
		}, "target x = %t3 slot 0 has skip policy keep; its outcome and target require none"},
		{"OnlyTestsEvalThatCannotFail", operatorFallbackPlan, func(p *AssignPlan) {
			p.Execute = append(p.Execute, &Gate{Cond: 3, Body: []Node{&Eval{Result: 4, Expr: intLit(7), Slots: i64Slots(1)}}})
			p.Commit[0].Outcome.Outcome, p.Commit[0].OnSkip = 4, KeepOnSkip
		}, "eval %t3 is only tested and cannot fail, so it decides nothing"},
		{"EvalSelectionsInSourceOrder", operatorPlan, func(p *AssignPlan) {
			// The check that calls runs before the one written after it.
			plain, working := p.Execute[0].(*Check), p.Execute[1].(*Check)
			plain.Result, working.Result = 1, 0
			p.Execute[0], p.Execute[1] = working, plain
			sels := evalAt(p, 4).Selections
			sels[0], sels[1] = SelectionRef{Expr: working.Expr, Outcome: 0, Tested: true}, SelectionRef{Expr: plain.Expr, Outcome: 1}
			Elaborate(p)
		}, `eval %t6 names %t0 for (MkStr(1) > "a"), where (n > 1) is the next selection its expression holds`},
		{"CheckSelectionsWrongOrder", checkSelectionGatePlan, func(p *AssignPlan) {
			// Non-failing || placed before failing checked read in Check.Selections.
			or := p.Execute[1].(*Check).Selections[0].Expr
			ra := read("arr", 0)
			ch := p.Execute[1].(*Check)
			ch.Result = 4
			ch.Expr = greater(plus(or, ra), intLit(3))
			ch.Selections = []SelectionRef{{Expr: or, Outcome: 0}, {Expr: ra, Outcome: 3}}
			p.Execute = []Node{
				p.Execute[0],
				&Eval{Result: 3, Expr: ra, Slots: i64Slots(1), Checked: true},
				ch,
				&Gate{Cond: 4, Body: []Node{&Eval{Result: 5, Expr: intLit(7), Slots: i64Slots(1)}}},
			}
			p.Commit[0].Outcome.Outcome = 5
		}, "check %t4 names %t0 for ((a > 9) || 4), where arr[0] is the next selection its expression holds"},
		{"CheckBareLeftOwnershipMismatch", firstCheckPlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[0][1].(*Check).Slots[0] = unmanagedSlot(str)
			p.Commit[0].Transfers = []Transfer{Copy, Copy}
			p.Skipped = nil
		}, "check %t2 takes %t1 as its left operand with mismatched ownership"},
		{"CheckBareLeftOwnerMismatch", firstGatePlan, func(p *AssignPlan) {
			firstAt(p, 0).Sides[1][0].(*Check).Slots[0].Owner = "other"
		}, "check %t3 slot 0 borrows from other, which does not own what it reads"},
		{"CheckBareLeftWholeMismatch", firstCheckPlan, func(p *AssignPlan) {
			side := firstAt(p, 0).Sides[0]
			side[0].(*Eval).Slots = []Slot{elementSlot(str, "sarr")}
			side[1].(*Check).Slots = []Slot{borrowedSlot(str, "sarr")}
			p.Commit[0].Transfers = []Transfer{Copy, Copy}
			p.Skipped = nil
		}, "check %t2 slot 0 has whole true for its borrow from sarr, and only a read of the name itself is whole"},
		{"CheckRepeatsOwnedReadAcrossSlots", twoReadCheckFallbackPlan, func(p *AssignPlan) {
			side := firstAt(p, 0).Sides[0]
			ch := side[2].(*Check)
			ch.Slots = []Slot{ownedSlot(str), ownedSlot(str)}
		}, "check %t3 repeats owned selection %t1 across 2 slots"},
		{"CheckBroadcastSlotTypeMismatch", nestedReadCheckPlan, func(p *AssignPlan) {
			i64, f64 := testType("I64"), testType("F64")
			ch := p.Execute[2].(*Check)
			ch.Expr = greater(ch.Expr.Left, tuple("Pair", 0, 1))
			ch.Slots = []Slot{unmanagedSlot(i64), unmanagedSlot(f64)}
			p.Commit = []Mapping{
				{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 2}, OnSkip: KeepOnSkip, Transfers: []Transfer{Store}},
				{Target: local("y", f64), Outcome: OutcomeRef{Outcome: 2, Slot: 1}, OnSkip: KeepOnSkip, Transfers: []Transfer{Store}},
			}
		}, "check %t2 slot 1 of type F64 does not fit its left operand %t1 of type I64"},
		{"CheckBroadcastSlotOwnershipMismatch", nestedReadCheckPlan, func(p *AssignPlan) {
			i64 := testType("I64")
			ch := p.Execute[2].(*Check)
			ch.Expr = greater(ch.Expr.Left, tuple("Pair", 0, 1))
			ch.Slots = []Slot{unmanagedSlot(i64), ownedSlot(i64)}
			p.Commit = []Mapping{
				{Target: local("x", i64), Outcome: OutcomeRef{Outcome: 2}, OnSkip: KeepOnSkip, Transfers: []Transfer{Store}},
				{Target: heapLocal("y", i64), Outcome: OutcomeRef{Outcome: 2, Slot: 1}, OnSkip: KeepOnSkip, Transfers: []Transfer{Move}},
			}
			p.Skipped = []OutcomeRef{{Outcome: 2, Slot: 1}}
			p.Replaced = []string{"y"}
		}, "check %t2 takes %t1 as its left operand with mismatched ownership"},
		{"MissingReadDrop", checkedConcatFallbackPlan, func(p *AssignPlan) {
			p.Read = nil
		}, "owned selection %t1 slot 0 is never released after its reader"},
		{"ExtraReadDrop", firstCheckPlan, func(p *AssignPlan) {
			p.Read = []OutcomeRef{{Outcome: 1}}
		}, "read-drop of %t1 slot 0, which is not a non-taken owned selection"},
		{"DuplicateReadDrop", checkedConcatFallbackPlan, func(p *AssignPlan) {
			p.Read = append(p.Read, p.Read[0])
		}, "read selection %t1 slot 0 dropped twice"},
		{"MissingExitDrop", twoReadCheckFallbackPlan, func(p *AssignPlan) {
			p.Exit = nil
		}, "live owned selection %t1 slot 0 is never released on a later selection's failure exit"},
		{"ExtraExitDrop", checkedConcatFallbackPlan, func(p *AssignPlan) {
			p.Exit = []OutcomeRef{{Outcome: 1}}
		}, "exit-drop of %t1 slot 0, which no later selection's failure exit leaves live"},
		{"DuplicateExitDrop", twoReadCheckFallbackPlan, func(p *AssignPlan) {
			p.Exit = append(p.Exit, p.Exit[0])
		}, "exit-drop of %t1 slot 0 dropped twice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.plan()
			Elaborate(p)
			tc.mutate(p)
			err := Validate(p, sameSpelling)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// A mapping's value is looked up for each mapping, so the lookup walks the
// value region and builds no list of the values: a plan of 256 targets once
// allocated 14 MB elaborating and validating.
func TestValueLookupAllocatesNothing(t *testing.T) {
	for name, p := range map[string]*AssignPlan{
		"plain":        swapPlan(),
		"selection":    checkSelectionTestedPlan(),
		"nested reads": mixedNestedReadsPlan(),
	} {
		ref := p.Commit[len(p.Commit)-1].Outcome
		if allocs := testing.AllocsPerRun(100, func() { p.value(ref.Outcome) }); allocs != 0 {
			t.Errorf("%s: a value lookup allocates %v times", name, allocs)
		}
		if allocs := testing.AllocsPerRun(100, func() { _, _ = p.outcomeType(ref) }); allocs != 0 {
			t.Errorf("%s: an outcome's type allocates %v times", name, allocs)
		}
	}
}

// Plan §12: a check's selection prints on its own lines just before the
// check, which spells its subtree as the selection's outcome, with inline
// drops where each value dies.
func TestRenderSelections(t *testing.T) {
	checkSelectionTested := checkSelectionTestedPlan()
	Elaborate(checkSelectionTested)
	want := `assign x
    source
        x = (Loud(10) ÷ (MkStr(1) > "a" && 5 || 7)) > 0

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
        %t4 = check I64 (Loud(10) ÷ %t0) > 0

    commit
        x = %t4 [on-skip=keep]
`
	if got := checkSelectionTested.Render(true); got != want {
		t.Fatalf("render mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	checkAnd := checkAndPlan()
	Elaborate(checkAnd)
	want = `assign x
    source
        x = ((1 > 9 || Loud(2)) + (MkStr(1) > "a" && Loud(3))) > 0

    execute
        %t0 = check owned Str MkStr(1) > "a"
        drop %t0
        %t1 =
            first I64
                %t2 = check I64 1 > 9
            fallback
                %t3 = eval I64 Loud(2)
        %t4 = check I64 (%t1 + (%t0 && Loud(3))) > 0

    commit
        x = %t4 [on-skip=keep]
`
	if got := checkAnd.Render(true); got != want {
		t.Fatalf("check taking an && apart mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	operator := operatorPlan()
	Elaborate(operator)
	want = `assign x
    source
        x = ((a > 9 || 4) + (MkStr(1) > "a" && d[0])) + (n > 1)

    execute
        %t0 = check I64 n > 1
        %t1 = check owned Str MkStr(1) > "a"
        drop %t1
        %t2 = eval I64 d[0] [on-oob=skip]
        %t3 =
            first I64
                %t4 = check I64 a > 9
            fallback
                %t5 = eval I64 4
        %t6 = eval I64 (%t3 + (%t1 && %t2)) + %t0

    commit
        x = %t6 [on-skip=keep]
`
	if got := operator.Render(true); got != want {
		t.Fatalf("conditions under operators mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// Plan §3: the selections that can fail and do no work run first, then those
// that do some, then the ||s that cannot fail, each in source order. The sides
// of an && run in order, each as it would alone, so a side after one that does
// work waits for it.
func TestSelectionsOrder(t *testing.T) {
	n := greater(ident("n"), intLit(0))
	loud1 := greater(call("Loud", intLit(1)), intLit(0))
	loud2 := greater(call("Loud", intLit(2)), intLit(0))
	cases := []struct {
		name string
		expr ast.Expression
		want []string
	}{
		{"a divide by a name waits", plus(&ast.ArrayRangeExpression{Array: ident("d"), Range: divide(intLit(7), ident("n"))}, n), []string{"(n > 0)", "d[(7 ÷ n)]"}},
		{"a remainder by zero waits", plus(greater(&ast.InfixExpression{Left: intLit(7), Operator: "%", Right: intLit(0)}, intLit(1)), n), []string{"(n > 0)", "((7 % 0) > 1)"}},
		{"a divide by a nonzero number is no work", plus(greater(divide(ident("n"), intLit(2)), intLit(1)), n), []string{"((n ÷ 2) > 1)", "(n > 0)"}},
		{"a divide by a negative number is no work", plus(greater(divide(ident("n"), &ast.PrefixExpression{Operator: "-", Right: intLit(2)}), intLit(1)), n), []string{"((n ÷ (-2)) > 1)", "(n > 0)"}},
		{"a divide by +-2 is no work", plus(greater(divide(ident("n"), &ast.PrefixExpression{Operator: "+", Right: &ast.PrefixExpression{Operator: "-", Right: intLit(2)}}), intLit(1)), n), []string{"((n ÷ (+(-2))) > 1)", "(n > 0)"}},
		{"a divide by -0 waits", plus(greater(divide(ident("n"), &ast.PrefixExpression{Operator: "-", Right: intLit(0)}), intLit(1)), n), []string{"(n > 0)", "((n ÷ (-0)) > 1)"}},
		{"a divide by 0.5 is no work", plus(greater(divide(ident("n"), floatLit(0.5)), intLit(1)), n), []string{"((n ÷ 0.5) > 1)", "(n > 0)"}},
		{"a divide by 0.0 waits", plus(greater(divide(ident("n"), floatLit(0)), intLit(1)), n), []string{"(n > 0)", "((n ÷ 0.0) > 1)"}},
		{"a divide by !2, which is 0, waits", plus(greater(divide(ident("n"), &ast.PrefixExpression{Operator: "!", Right: intLit(2)}), intLit(1)), n), []string{"(n > 0)", "((n ÷ (!2)) > 1)"}},
		{"a call waits", plus(loud1, n), []string{"(n > 0)", "(Loud(1) > 0)"}},
		{"a concatenation waits", plus(logicalAnd(greater(concat(ident("s"), strLit("!")), strLit("a")), intLit(1)), n), []string{"(n > 0)", `tested ((s ⊕ "!") > "a")`}},
		{"an array literal waits", plus(&ast.ArrayRangeExpression{Array: &ast.ArrayLiteral{Rows: [][]ast.Expression{{intLit(7)}}}, Range: ident("n")}, n), []string{"(n > 0)", "[7][n]"}},
		{"two that work keep their order", plus(loud2, loud1), []string{"(Loud(2) > 0)", "(Loud(1) > 0)"}},
		{"an || that cannot fail runs last", plus(logicalOr(greater(ident("a"), intLit(9)), intLit(4)), loud1), []string{"(Loud(1) > 0)", "((a > 9) || 4)"}},
		{"an || whose last side can fail runs as a check", plus(loud1, logicalOr(greater(ident("a"), intLit(9)), plus(&ast.PrefixExpression{Operator: "-", Right: plus(intLit(1), n)}, intLit(1)))), []string{"((a > 9) || ((-(1 + (n > 0))) + 1))", "(Loud(1) > 0)"}},
		{"an || that ends in an && runs as a check, even if only a call's argument can fail", plus(logicalOr(n, logicalAnd(call("Id", read("d", 9)), intLit(5))), loud1), []string{"((n > 0) || (Id(d[9]) && 5))", "(Loud(1) > 0)"}},
		{"a side after one that works waits for it", plus(logicalAnd(loud1, n), greater(ident("a"), intLit(0))), []string{"(a > 0)", "tested (Loud(1) > 0)", "(n > 0)"}},
		{"a side after one that does no work waits for nothing", plus(loud1, logicalAnd(greater(ident("a"), intLit(0)), n)), []string{"tested (a > 0)", "(n > 0)", "(Loud(1) > 0)"}},
		{"a side that waits runs its own check that does no work first", plus(logicalAnd(loud1, plus(loud2, n)), intLit(1)), []string{"tested (Loud(1) > 0)", "(n > 0)", "(Loud(2) > 0)"}},
		{"a side that is no selection reads what it holds", plus(logicalAnd(plus(n, intLit(1)), loud1), intLit(1)), []string{"(n > 0)", "(Loud(1) > 0)"}},
		{"a side waits for work below an operator too", plus(logicalAnd(plus(loud1, intLit(1)), plus(n, intLit(1))), greater(ident("a"), intLit(0))), []string{"(a > 0)", "(Loud(1) > 0)", "(n > 0)"}},
		{"a side waits for every check that works in the side before it", plus(logicalAnd(plus(loud1, loud2), n), greater(ident("a"), intLit(0))), []string{"(a > 0)", "(Loud(1) > 0)", "(Loud(2) > 0)", "(n > 0)"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, sel := range Selections(tc.expr) {
				text := sel.Expr.String()
				if sel.Tested {
					text = "tested " + text
				}
				got = append(got, text)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("selections of %s = %q, want %q", tc.expr, got, tc.want)
			}
		})
	}
}

// Every level of a nest of &&s adds to the same lists. Were each to sort or copy
// again what the levels below it hold, twice the depth would take four times the
// memory.
func TestSelectionsNestedAndsMemory(t *testing.T) {
	n := greater(ident("n"), intLit(0))
	loud := greater(call("Loud", intLit(1)), intLit(0))
	var bytes []uint64
	for _, depth := range []int{256, 512} {
		var nest ast.Expression = ident("a")
		for range depth {
			nest = plus(logicalAnd(loud, nest), n)
		}

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		Selections(nest)
		runtime.ReadMemStats(&after)
		bytes = append(bytes, after.TotalAlloc-before.TotalAlloc)
	}
	if bytes[1] > 3*bytes[0] {
		t.Fatalf("512 levels take %d bytes, more than three times the %d of 256", bytes[1], bytes[0])
	}
}

// Plan §3, §12: checked reads split out before their consumer in checks-first
// order; inline Read, Exit, and Skipped drops print where each value dies, and
// replaced bindings print in the release block after commit.
func TestRenderChecksFirst(t *testing.T) {
	concatFallback := checkedConcatFallbackPlan()
	Elaborate(concatFallback)
	want := `assign s
    source
        s = ((sarr[i] ⊕ "!") > "a") || h

    execute
        %t0 =
            first Str
                %t1 = eval owned Str sarr[i] [on-oob=fallback]
                %t2 = check owned Str (%t1 ⊕ "!") > "a"
                drop %t2 [on-fallback]
                drop %t1
            fallback
                %t3 = eval borrowed Str h

    commit
        s = %t0 [move %t2] [copy %t3]

    release
        drop s [replaced]
`
	if got := concatFallback.Render(true); got != want {
		t.Fatalf("checked concat fallback mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	twoRead := twoReadCheckFallbackPlan()
	Elaborate(twoRead)
	want = `assign s
    source
        s = (sarr[i] > sarr[j]) || h

    execute
        %t0 =
            first Str
                %t1 = eval owned Str sarr[i] [on-oob=fallback]
                %t2 = eval owned Str sarr[j] [on-oob=fallback]
                drop %t1 [on-fallback]
                %t3 = check owned Str %t1 > %t2
                drop %t3 [on-fallback]
                drop %t2
            fallback
                %t4 = eval borrowed Str h

    commit
        s = %t0 [move %t3] [copy %t4]

    release
        drop s [replaced]
`
	if got := twoRead.Render(true); got != want {
		t.Fatalf("two-read check fallback mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	divideTwo := divideTwoReadsPlan()
	Elaborate(divideTwo)
	want = `assign x
    source
        x = (10 ÷ a[i]) + (20 ÷ b[j])

    execute
        %t0 = eval I64 a[i] [on-oob=skip]
        %t1 = eval I64 b[j] [on-oob=skip]
        %t2 = eval I64 (10 ÷ %t0) + (20 ÷ %t1)

    commit
        x = %t2 [on-skip=keep]
`
	if got := divideTwo.Render(true); got != want {
		t.Fatalf("divide two reads mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	mixed := mixedNestedReadsPlan()
	Elaborate(mixed)
	want = `assign s
    source
        s = sarr[k] ⊕ mat[i][arr[j]]

    execute
        %t0 = eval owned Str sarr[k] [on-oob=skip]
        %t1 = eval owned [Str] mat[i] [on-oob=skip]
        drop %t0 [on-skip]
        %t2 = eval I64 arr[j] [on-oob=skip]
        drop %t1 [on-skip]
        drop %t0 [on-skip]
        %t3 = eval owned Str %t1[%t2] [on-oob=skip]
        drop %t1
        drop %t0 [on-skip]
        %t4 = eval owned Str %t0 ⊕ %t3
        drop %t3
        drop %t0

    commit
        s = %t4 [move] [on-skip=keep]

    release
        drop s [replaced]
`
	if got := mixed.Render(true); got != want {
		t.Fatalf("mixed nested reads mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
