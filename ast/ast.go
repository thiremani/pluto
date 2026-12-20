package ast

import (
	"bytes"
	"fmt"
	"maps"
	"strings"

	"github.com/thiremani/pluto/token"
)

// The base Node interface
type Node interface {
	Tok() token.Token
	String() string
}

// All statement nodes implement this
type Statement interface {
	Node
	statementNode()
}

// All expression nodes implement this
type Expression interface {
	Node
	expressionNode()
}

type Program struct {
	Statements []Statement
}

type Code struct {
	Statements []Statement
}

func NewCode() *Code {
	return &Code{}
}

// Append adds declarations from another Code in order.
func (c *Code) Append(other *Code) {
	c.Statements = append(c.Statements, other.Statements...)
}

// StructStatement represents a struct constant definition in a .pt file.
// For example:
//
//	p = Person
//	  : name age
//	    "Tejas" 35
type StructStatement struct {
	Token token.Token // The token.ASSIGN token
	Name  *Identifier
	Value *StructLiteral
}

func (ss *StructStatement) statementNode() {}

func (ss *StructStatement) Tok() token.Token {
	return ss.Token
}

func (ss *StructStatement) String() string {
	var out bytes.Buffer
	out.WriteString(ss.Name.String())
	out.WriteString(" = ")
	out.WriteString(ss.Value.String())
	return out.String()
}

func (p *Program) Tok() token.Token {
	if len(p.Statements) > 0 {
		return p.Statements[0].Tok()
	} else {
		return token.Token{
			Type:    token.EOF,
			Literal: "",
		}
	}
}

func (p *Program) String() string {
	var out bytes.Buffer

	for _, s := range p.Statements {
		out.WriteString(s.String())
	}

	return out.String()
}

func printVec(a []Expression) string {
	if len(a) == 0 {
		return ""
	}

	ret := a[0].String()
	for _, val := range a[1:] {
		n := val
		ret += ", "
		ret += n.String()
	}

	return ret
}

func toExpressionVec(idents []*Identifier) []Expression {
	ret := []Expression{}
	for _, val := range idents {
		ret = append(ret, val)
	}
	return ret
}

// Statements
// ConstStatement represents a constant assignment in a .pt file.
// For example: PI = 3.14159
type ConstStatement struct {
	Token token.Token   // The token.ASSIGN token
	Name  []*Identifier // Constant names
	Value []Expression  // The literal expression(s) representing the constant
}

func (cs *ConstStatement) statementNode() {}

func (cs *ConstStatement) Tok() token.Token {
	return cs.Token
}

func (cs *ConstStatement) String() string {
	var out bytes.Buffer

	out.WriteString(printVec(toExpressionVec(cs.Name)))
	out.WriteString(" = ")

	out.WriteString(printVec(cs.Value))

	return out.String()
}

type LetStatement struct {
	Token     token.Token // the token.ASSIGN token
	Name      []*Identifier
	Value     []Expression
	Condition []Expression
	Src       string // the source the file spells it with; a plan requires one, so a caller that builds a statement sets it too
}

func (ls *LetStatement) statementNode()   {}
func (ls *LetStatement) Tok() token.Token { return ls.Token }
func (ls *LetStatement) String() string {
	var out bytes.Buffer

	out.WriteString(printVec(toExpressionVec(ls.Name)))
	out.WriteString(" = ")

	// The parser flattens a gate's top-level && chain into its conditions.
	conds := make([]string, len(ls.Condition))
	for i, cond := range ls.Condition {
		conds[i] = cond.String()
	}
	if len(conds) > 0 {
		out.WriteString(strings.Join(conds, " && "))
		out.WriteString(" ")
	}

	if len(ls.Value) > 0 {
		out.WriteString(printVec(ls.Value))
	}

	return out.String()
}

type PrintStatement struct {
	Token      token.Token // the first token of the expression
	Expression *CallExpression
	Src        string // the source the file spells it with; a plan requires one, so a caller that builds a statement sets it too
}

func (ps *PrintStatement) statementNode()   {}
func (ps *PrintStatement) Tok() token.Token { return ps.Token }
func (ps *PrintStatement) String() string {
	return printVec(ps.Expression.Arguments)
}

type BlockStatement struct {
	Token      token.Token // the { token
	Statements []Statement
}

func (bs *BlockStatement) statementNode()   {}
func (bs *BlockStatement) Tok() token.Token { return bs.Token }
func (bs *BlockStatement) String() string {
	var out bytes.Buffer

	for _, s := range bs.Statements {
		out.WriteString(s.String())
	}

	return out.String()
}

// Expressions
type Identifier struct {
	Token token.Token // the token.IDENT token
	Value string
}

func (i *Identifier) expressionNode()  {}
func (i *Identifier) Tok() token.Token { return i.Token }
func (i *Identifier) String() string   { return i.Value }

type IntegerLiteral struct {
	Token token.Token
	Value int64
}

func (il *IntegerLiteral) expressionNode()  {}
func (il *IntegerLiteral) Tok() token.Token { return il.Token }
func (il *IntegerLiteral) String() string   { return il.Token.Literal }

type FloatLiteral struct {
	Token token.Token
	Value float64
}

func (fl *FloatLiteral) expressionNode()  {}
func (fl *FloatLiteral) Tok() token.Token { return fl.Token }
func (fl *FloatLiteral) String() string   { return fl.Token.Literal }

type StringLiteral struct {
	Token token.Token
}

func (sl *StringLiteral) expressionNode()  {}
func (sl *StringLiteral) Tok() token.Token { return sl.Token }
func (sl *StringLiteral) String() string   { return `"` + sl.Token.Literal + `"` }

// RangeLiteral represents start:stop[:step]
type RangeLiteral struct {
	Token token.Token // the first ':' token
	Start Expression  // e.g. the “0” in 0:5 or x in x:y
	Stop  Expression  // the “5” in 0:5
	Step  Expression  // optional; nil if omitted
}

func (rl *RangeLiteral) expressionNode()  {}
func (rl *RangeLiteral) Tok() token.Token { return rl.Token }
func (rl *RangeLiteral) String() string {
	if rl.Step != nil {
		return fmt.Sprintf("%s:%s:%s",
			rl.Start.String(), rl.Stop.String(), rl.Step.String())
	}
	return fmt.Sprintf("%s:%s", rl.Start.String(), rl.Stop.String())
}

type ArrayLiteral struct {
	Token   token.Token      // the '[' token
	Block   bool             // '[' is followed by a newline; source rows form two layout axes
	Headers []string         // column names; empty for arrays and unnamed tables
	Rows    [][]Expression   // row data
	Indices map[string][]int // named row indices like "books": [2,3]
	// Sample follows an empty array's brackets (`[]0`, `[]plane`) and gives
	// its element type; it is typed, never evaluated.
	Sample Expression
	// ColumnTypes holds the zero value written on each header of a table
	// without rows (`Score(0)`), in header order; nil marks a header
	// written without one.
	ColumnTypes []Expression
}

func (al *ArrayLiteral) expressionNode()  {}
func (al *ArrayLiteral) Tok() token.Token { return al.Token }
func (al *ArrayLiteral) String() string {
	var out bytes.Buffer
	out.WriteString("[")
	if len(al.Headers) == 0 && !al.Block {
		if len(al.Rows) == 1 {
			writeArrayRow(&out, al.Rows[0])
		}
		out.WriteString("]")
		if al.Sample != nil {
			out.WriteString(al.Sample.String())
		}
		return out.String()
	}

	// Print headers if present
	if len(al.Headers) > 0 {
		out.WriteString("\n  : ")
		for j, header := range al.Headers {
			if j > 0 {
				out.WriteString(" ")
			}
			out.WriteString(header)
			if j < len(al.ColumnTypes) && al.ColumnTypes[j] != nil {
				out.WriteString("(")
				out.WriteString(al.ColumnTypes[j].String())
				out.WriteString(")")
			}
		}
	}

	// Print rows
	for _, row := range al.Rows {
		var line bytes.Buffer
		writeArrayRow(&line, row)
		out.WriteString("\n    ")
		out.WriteString(indentLayout(line.String(), "    "))
	}

	if al.Block || len(al.Headers) > 0 || len(al.Rows) > 0 {
		out.WriteString("\n")
	}
	out.WriteString("]")
	if al.Sample != nil {
		out.WriteString(al.Sample.String())
	}
	return out.String()
}

// indentLayout indents each line of a block literal's row after its first by
// indent, the row's own, so a literal nested in the row keeps its layout. A
// line break inside a string literal is the string's text and stays as it is.
func indentLayout(s, indent string) string {
	var out strings.Builder
	quoted, escaped := false, false
	for _, r := range s {
		out.WriteRune(r)
		switch {
		case escaped:
			escaped = false
		case quoted && r == '\\':
			escaped = true
		case r == '"':
			quoted = !quoted
		case r == '\n' && !quoted:
			out.WriteString(indent)
		}
	}
	return out.String()
}

func writeArrayRow(out *bytes.Buffer, row []Expression) {
	for i, expr := range row {
		if i > 0 {
			out.WriteString(" ")
		}
		if expr == nil {
			out.WriteString("<nil>")
			continue
		}
		out.WriteString(expr.String())
	}
}

// StructLiteral represents a struct value declared in .pt code mode.
// Example:
// p = Person
//
//	: name age
//	  "Tejas" 35
type StructLiteral struct {
	Token   token.Token // the type name token (e.g. "Person")
	Headers []token.Token
	Row     []Expression // Single value row for this struct definition/usage
}

func (sl *StructLiteral) expressionNode()  {}
func (sl *StructLiteral) Tok() token.Token { return sl.Token }
func (sl *StructLiteral) String() string {
	var out bytes.Buffer
	out.WriteString(sl.Token.Literal)

	if len(sl.Headers) > 0 {
		out.WriteString("\n  : ")
		for i, header := range sl.Headers {
			if i > 0 {
				out.WriteString(" ")
			}
			out.WriteString(header.Literal)
		}
	}

	if len(sl.Row) > 0 {
		out.WriteString("\n    ")
		for i, expr := range sl.Row {
			if i > 0 {
				out.WriteString(" ")
			}
			out.WriteString(expr.String())
		}
	}
	return out.String()
}

// ArrayRangeExpression represents arr[expr] accesses, where expr can be either
// a single index or a range literal (e.g., arr[0:5]).
type ArrayRangeExpression struct {
	Token token.Token // the '[' token
	Array Expression  // base array expression
	Range Expression  // index or range expression inside the brackets
}

func (ar *ArrayRangeExpression) expressionNode()  {}
func (ar *ArrayRangeExpression) Tok() token.Token { return ar.Token }
func (ar *ArrayRangeExpression) String() string {
	return fmt.Sprintf("%s[%s]", ar.Array.String(), ar.Range.String())
}

// DotExpression represents field access: base.field
type DotExpression struct {
	Token token.Token // the '.' token
	Left  Expression
	Field string
}

func (de *DotExpression) expressionNode()  {}
func (de *DotExpression) Tok() token.Token { return de.Token }
func (de *DotExpression) String() string {
	return fmt.Sprintf("%s.%s", de.Left.String(), de.Field)
}

// Operation is an operator applied to its operands, in source order: a
// prefix's one or an infix's two.
type Operation interface {
	Expression
	Op() string
	Operands() []Expression
}

type PrefixExpression struct {
	Token    token.Token // The prefix token, e.g. !
	Operator string
	Right    Expression
}

func (pe *PrefixExpression) expressionNode()        {}
func (pe *PrefixExpression) Tok() token.Token       { return pe.Token }
func (pe *PrefixExpression) Op() string             { return pe.Operator }
func (pe *PrefixExpression) Operands() []Expression { return []Expression{pe.Right} }
func (pe *PrefixExpression) String() string {
	var out bytes.Buffer

	out.WriteString("(")
	out.WriteString(pe.Operator)
	if pe.Right != nil {
		out.WriteString(pe.Right.String())
	} else {
		out.WriteString("<nil>")
	}
	out.WriteString(")")

	return out.String()
}

type InfixExpression struct {
	Token    token.Token // The operator token, e.g. +
	Left     Expression
	Operator string
	Right    Expression
}

// IsLogicalOr reports whether ie is a logical OR infix expression.
func (ie *InfixExpression) IsLogicalOr() bool {
	return ie.Operator == token.SYM_COND_OR
}

// IsLogicalOr returns exp as an infix logical OR expression.
func IsLogicalOr(exp Expression) (*InfixExpression, bool) {
	infix, ok := exp.(*InfixExpression)
	if !ok || !infix.IsLogicalOr() {
		return nil, false
	}
	return infix, true
}

// IsLogicalAnd reports whether ie is a logical AND infix expression.
func (ie *InfixExpression) IsLogicalAnd() bool {
	return ie.Operator == token.SYM_COND_AND
}

// IsLogicalAnd returns exp as an infix logical AND expression.
func IsLogicalAnd(exp Expression) (*InfixExpression, bool) {
	infix, ok := exp.(*InfixExpression)
	if !ok || !infix.IsLogicalAnd() {
		return nil, false
	}
	return infix, true
}

// LogicalSides lists the sides of a chain of the logical operator op in the
// order they run, however it is grouped: an && chain's conditions and then its
// value, or an || chain's sides in the order they are tried. Any other
// expression, a chain of the other operator included, is its own one side.
func LogicalSides(expr Expression, op string) []Expression {
	var sides []Expression
	pending := []Expression{expr}
	for len(pending) > 0 {
		i := len(pending) - 1
		node := pending[i]
		pending = pending[:i]

		if infix, ok := node.(*InfixExpression); ok && infix.Operator == op {
			pending = append(pending, infix.Right, infix.Left)
			continue
		}
		sides = append(sides, node)
	}
	return sides
}

// LastAndOperand returns the last operand of expr's && chain, however it is
// grouped: expr itself unless it is an &&, whose right side ends the chain.
func LastAndOperand(expr Expression) Expression {
	for {
		and, ok := IsLogicalAnd(expr)
		if !ok {
			return expr
		}
		expr = and.Right
	}
}

func (ie *InfixExpression) expressionNode()        {}
func (ie *InfixExpression) Tok() token.Token       { return ie.Token }
func (ie *InfixExpression) Op() string             { return ie.Operator }
func (ie *InfixExpression) Operands() []Expression { return []Expression{ie.Left, ie.Right} }
func (ie *InfixExpression) String() string {
	var out bytes.Buffer

	out.WriteString("(")
	if ie.Left != nil {
		out.WriteString(ie.Left.String())
	} else {
		out.WriteString("<nil>")
	}
	out.WriteString(" " + ie.Operator + " ")
	if ie.Right != nil {
		out.WriteString(ie.Right.String())
	} else {
		out.WriteString("<nil>")
	}
	out.WriteString(")")

	return out.String()
}

type FuncStatement struct {
	Token      token.Token // The identifier
	Parameters []*Identifier
	Outputs    []*Identifier
	Body       *BlockStatement
}

func (fl *FuncStatement) statementNode()   {}
func (fl *FuncStatement) Tok() token.Token { return fl.Token }
func (fl *FuncStatement) String() string {
	var out bytes.Buffer

	params := []string{}
	for _, p := range fl.Parameters {
		params = append(params, p.String())
	}

	out.WriteString(fl.Tok().Literal)
	out.WriteString("(")
	out.WriteString(strings.Join(params, ", "))
	out.WriteString(") ")
	out.WriteString(fl.Body.String())

	return out.String()
}

type CallExpression struct {
	Token     token.Token // The '(' token
	Function  *Identifier // Identifier or FunctionLiteral
	Arguments []Expression
}

func (ce *CallExpression) expressionNode()  {}
func (ce *CallExpression) Tok() token.Token { return ce.Token }
func (ce *CallExpression) String() string {
	var out bytes.Buffer

	args := []string{}
	for _, a := range ce.Arguments {
		args = append(args, a.String())
	}

	out.WriteString(ce.Function.String())
	out.WriteString("(")
	out.WriteString(strings.Join(args, ", "))
	out.WriteString(")")

	return out.String()
}

// ExprChildren returns the immediate child expressions of an AST node.
// Returns nil for leaf nodes (Identifier, IntegerLiteral, FloatLiteral,
// StringLiteral).
func ExprChildren(expr Expression) []Expression {
	switch e := expr.(type) {
	case Operation:
		return e.Operands()
	case *CallExpression:
		return e.Arguments
	case *ArrayLiteral:
		children := []Expression{}
		for _, row := range e.Rows {
			children = append(children, row...)
		}
		return children
	case *StructLiteral:
		return append([]Expression(nil), e.Row...)
	case *ArrayRangeExpression:
		return []Expression{e.Array, e.Range}
	case *DotExpression:
		return []Expression{e.Left}
	case *RangeLiteral:
		children := []Expression{e.Start, e.Stop}
		if e.Step != nil {
			children = append(children, e.Step)
		}
		return children
	}
	return nil
}

// RewriteExpr rewrites the immediate child expressions of expr using rewrite.
// If every child is unchanged, the original expr is returned.
// The returned expression keeps the same concrete root type as expr.
func RewriteExpr(expr Expression, rewrite func(Expression) Expression) Expression {
	switch e := expr.(type) {
	case *InfixExpression:
		left := rewrite(e.Left)
		right := rewrite(e.Right)
		if left == e.Left && right == e.Right {
			return expr
		}
		return &InfixExpression{
			Token:    e.Token,
			Left:     left,
			Operator: e.Operator,
			Right:    right,
		}
	case *PrefixExpression:
		right := rewrite(e.Right)
		if right == e.Right {
			return expr
		}
		return &PrefixExpression{
			Token:    e.Token,
			Operator: e.Operator,
			Right:    right,
		}
	case *CallExpression:
		args, changed := rewriteExprSlice(e.Arguments, rewrite)
		if !changed {
			return expr
		}
		return &CallExpression{
			Token:     e.Token,
			Function:  e.Function,
			Arguments: args,
		}
	case *ArrayLiteral:
		rowsChanged := false
		rows := make([][]Expression, len(e.Rows))
		for i, row := range e.Rows {
			rewrittenRow, changed := rewriteExprSlice(row, rewrite)
			rows[i] = rewrittenRow
			rowsChanged = rowsChanged || changed
		}
		if !rowsChanged {
			return expr
		}
		return &ArrayLiteral{
			Token:       e.Token,
			Block:       e.Block,
			Headers:     append([]string(nil), e.Headers...),
			Rows:        rows,
			Indices:     maps.Clone(e.Indices),
			Sample:      e.Sample,
			ColumnTypes: e.ColumnTypes,
		}
	case *StructLiteral:
		row, changed := rewriteExprSlice(e.Row, rewrite)
		if !changed {
			return expr
		}
		return &StructLiteral{
			Token:   e.Token,
			Headers: append([]token.Token(nil), e.Headers...),
			Row:     row,
		}
	case *ArrayRangeExpression:
		arrayExpr := rewrite(e.Array)
		rangeExpr := rewrite(e.Range)
		if arrayExpr == e.Array && rangeExpr == e.Range {
			return expr
		}
		return &ArrayRangeExpression{
			Token: e.Token,
			Array: arrayExpr,
			Range: rangeExpr,
		}
	case *DotExpression:
		left := rewrite(e.Left)
		if left == e.Left {
			return expr
		}
		return &DotExpression{
			Token: e.Token,
			Left:  left,
			Field: e.Field,
		}
	case *RangeLiteral:
		start := rewrite(e.Start)
		stop := rewrite(e.Stop)
		step := e.Step
		if e.Step != nil {
			step = rewrite(e.Step)
		}
		if start == e.Start && stop == e.Stop && step == e.Step {
			return expr
		}
		return &RangeLiteral{
			Token: e.Token,
			Start: start,
			Stop:  stop,
			Step:  step,
		}
	default:
		return expr
	}
}

func rewriteExprSlice(src []Expression, rewrite func(Expression) Expression) ([]Expression, bool) {
	if len(src) == 0 {
		return nil, false
	}
	out := make([]Expression, len(src))
	changed := false
	for i, expr := range src {
		out[i] = rewrite(expr)
		changed = changed || out[i] != expr
	}
	if !changed {
		return src, false
	}
	return out, true
}
