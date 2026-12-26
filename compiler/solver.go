package compiler

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/token"
	"tinygo.org/x/go-llvm"
)

type RangeInfo struct {
	Name     string
	RangeLit *ast.RangeLiteral
}

// CondMode classifies how a comparison in value position is lowered.
type CondMode int

const (
	CondNone   CondMode = iota // Normal expression (not a comparison in value position)
	CondScalar                 // Scalar: extract LHS value, branch on condition
	CondArray                  // Array: element-wise mask, LHS where condition holds else 0 (length-preserving)
	CondOr                     // Fallback OR in value position: first side to yield wins per slot
	CondAnd                    // Gating AND in value position: yields the right side only when the left yields
)

type ExprInfo struct {
	Ranges               []*RangeInfo   // either value from *ast.Identifier or a newly created value from tmp identifier for *ast.RangeLiteral
	CollectRanges        []*RangeInfo   // ranges owned and materialized internally by this expression's collector (array literals)
	Rewrite              ast.Expression // expression rewritten with a literal -> compiler-local value, e.g. (0:11) -> $ts_iter_0.
	ExprLen              int
	OutTypes             []Type
	InvalidCount         bool   // Count unknown after a reported error: an undefined call, a misaligned operator, or a value built on one
	HasRanges            bool   // True if expression involves ranges (propagated upward during typing)
	LoopInside           bool   // For CallExpression: true if function handles iteration, false if call site handles it
	CallParamTypes       []Type // Solver-selected call params for the original expression shape
	ScalarCallParamTypes []Type // Param types to use once outer loops consume ranges into scalars
	// ScalarCallVariantEnsured records that the solver ensured a distinct
	// nonbuiltin scalar specialization is available for lowering.
	ScalarCallVariantEnsured bool
	CompareModes             []CondMode    // Per-slot lowering mode for comparisons in value position (nil for non-comparisons)
	ArrayShape               []uint64      // Statically known dimensions for array literals; nil when runtime-dependent
	RangeDriverCond          bool          // Statement condition that only drives the loop (a bare range); true implies len(Ranges) > 0.
	YieldEffects             []YieldEffect // Per-output guarantee for a typed source expression; nil on lowering rewrites.
}

// HasCondScalar returns true if any slot is a scalar conditional expression.
func (info *ExprInfo) HasCondScalar() bool {
	for _, m := range info.CompareModes {
		if m == CondScalar {
			return true
		}
	}
	return false
}

// HasAnyComparison returns true if any slot is a comparison in value position
// (a scalar conditional or an array mask).
func (info *ExprInfo) HasAnyComparison() bool {
	for _, m := range info.CompareModes {
		if m == CondScalar || m == CondArray {
			return true
		}
	}
	return false
}

func (info *ExprInfo) HasFallbackOr() bool {
	for _, m := range info.CompareModes {
		if m == CondOr {
			return true
		}
	}
	return false
}

// HasCondAnd returns true if any slot is a value-position gating && result.
func (info *ExprInfo) HasCondAnd() bool {
	for _, m := range info.CompareModes {
		if m == CondAnd {
			return true
		}
	}
	return false
}

// IsMask reports whether output slot i is an array mask — a heap-owned,
// length-preserving value that must be freed if it is not moved into a result
// slot. Bounds- and nil-safe so cleanup paths can call it on any slot index.
func (info *ExprInfo) IsMask(i int) bool {
	return info != nil && i < len(info.CompareModes) && info.CompareModes[i] == CondArray
}

// IsCondScalar reports whether output slot i is a scalar comparison in value
// position, which yields its left operand.
func (info *ExprInfo) IsCondScalar(i int) bool {
	return info.CompareModes[i] == CondScalar
}

// HasCondExpr returns true if any slot adds conditional value control flow — a
// scalar comparison, a ||, or a &&. Array masks are deliberately excluded:
// mask construction adds no comparison failure of its own, while operand and
// bounds failures remain attached to the expressions that produce them.
func (info *ExprInfo) HasCondExpr() bool {
	for _, m := range info.CompareModes {
		if m == CondScalar || m == CondOr || m == CondAnd {
			return true
		}
	}
	return false
}

// HasRangeDrivers reports whether a range drives the expression. HandleRanges
// records in Ranges, once the root is typed, every driver under a node it
// visits, a format width's included; HasRanges, which typing sets, also marks
// one where it does not go: in a block literal's cells.
func (info *ExprInfo) HasRangeDrivers() bool {
	return info.HasRanges || len(info.Ranges) > 0
}

// ExprKey combines a script-root or function-specialization key with an expression.
type ExprKey struct {
	FuncNameMangled string
	Expr            ast.Expression
}

// key constructs an ExprKey for cache lookups
func key(funcNameMangled string, expr ast.Expression) ExprKey {
	return ExprKey{FuncNameMangled: funcNameMangled, Expr: expr}
}

// TypeSolver infers the types of various expressions
// It is mainly needed to infer the output types of a function
// given input arguments
type pendingAssignment struct {
	funcNameMangled string
	name            string
	expr            ast.Expression
	exprOutIdx      int
}

type walkedSpecialization struct {
	info     *FuncInfo
	template *ast.FuncStatement
}

type TypeSolver struct {
	ScriptCompiler     *ScriptCompiler
	Scopes             []Scope[Type]
	FuncNameMangled    string // current script root or function specialization key
	Converging         bool   // current closure pass changed at least one cached output
	Errors             []*token.CompileError
	ExprCache          map[ExprKey]*ExprInfo
	TmpCounter         int  // tmpCounter for uniquely naming temporary variables
	InValueExpr        bool // value position (LetStatement conditions/values, prints; inherited by nested exprs): comparisons yield their LHS and chain, ||/&& gate and fall back. Every expression context is a value position now; the flag guards statement-structure typing.
	PendingAssignments map[pendingAssignment]struct{}
	walkedFuncs        map[string]walkedSpecialization // specializations walked in the current pass
	firstUnresolved    *ast.FuncStatement
	storageRevision    uint64          // increments when a previously observed binding slot widens
	previousSlotTypes  map[string]Type // prior walk's slots for the body being inferred

	// A statement's value call -> the statement's names from the call's first slot on.
	callDests map[*ast.CallExpression][]*ast.Identifier

	// The expressions whose value nothing reads, only whether they yield: a
	// condition, the left side of an &&, and both sides of an || or an && so
	// used. Only an || or an && asks about itself.
	tested map[ast.Expression]bool

	recLimit recursionLimit
}

func NewTypeSolver(sc *ScriptCompiler) *TypeSolver {
	return &TypeSolver{
		ScriptCompiler:     sc,
		Scopes:             []Scope[Type]{NewScope[Type](FuncScope)},
		FuncNameMangled:    sc.ScriptMangled,
		Converging:         false,
		Errors:             []*token.CompileError{},
		ExprCache:          sc.Compiler.ExprCache,
		TmpCounter:         0,
		PendingAssignments: make(map[pendingAssignment]struct{}),
		walkedFuncs:        make(map[string]walkedSpecialization),
		callDests:          make(map[*ast.CallExpression][]*ast.Identifier),
		tested:             make(map[ast.Expression]bool),
		recLimit:           newRecursionLimit(maxActiveRecursiveSpecializations),
	}
}

func (ts *TypeSolver) recordBindingSlotType(name string, typ Type) {
	if typ.Kind() == UnresolvedKind {
		return
	}
	f := ts.ScriptCompiler.Compiler.FuncCache[ts.FuncNameMangled]
	if f == nil {
		panic(fmt.Sprintf("internal: missing cached body %s while recording variable %s", ts.FuncNameMangled, name))
	}
	previous, exists := f.Vars[name]
	if !exists {
		previous, exists = ts.previousSlotTypes[name]
	}
	if exists {
		// Rewalks retain storage learned from later statements. Publishing it
		// only after the declaration keeps name resolution in source order.
		if bindingSlotCompatible(typ, previous) {
			typ = mergeBindingSlotType(typ, previous)
		}
		if !TypeEqual(previous, typ) {
			ts.storageRevision++
		}
	}
	f.Vars[name] = typ
}

// resolveBindingSlotType computes the binding slot type for a resolved RHS and
// persists the result for later code generation.
// currentType must either be Unresolved or bindingSlotCompatible with newType.
func (ts *TypeSolver) resolveBindingSlotType(name string, currentType, newType Type) Type {
	slotType := newType
	if currentType.Kind() != UnresolvedKind {
		slotType = mergeBindingSlotType(currentType, newType)
	}
	ts.recordBindingSlotType(name, slotType)
	return slotType
}

func (ts *TypeSolver) concatArrayTypes(leftArr, rightArr Array, tok token.Token) Type {
	if leftArr.Rank != rightArr.Rank {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: tok,
			Msg:   fmt.Sprintf("cannot concatenate arrays with different ranks: %d and %d", leftArr.Rank, rightArr.Rank),
		})
		return Unresolved{}
	}

	leftElemType := leftArr.ElemType
	rightElemType := rightArr.ElemType

	if leftElemType.Kind() == UnresolvedKind {
		return Array{ElemType: rightElemType, Rank: leftArr.Rank}
	}

	if rightElemType.Kind() == UnresolvedKind {
		return Array{ElemType: leftElemType, Rank: leftArr.Rank}
	}

	if leftElemType.Kind() == rightElemType.Kind() {
		// For string arrays, normalize to StrH if either side is StrH.
		// This ensures consistent ownership semantics (runtime always heap-copies).
		if leftElemType.Kind() == StrKind && (IsStrH(leftElemType) || IsStrH(rightElemType)) {
			return Array{ElemType: StrH{}, Rank: leftArr.Rank}
		}
		return Array{ElemType: leftElemType, Rank: leftArr.Rank}
	}

	if (leftElemType.Kind() == IntKind && rightElemType.Kind() == FloatKind) ||
		(leftElemType.Kind() == FloatKind && rightElemType.Kind() == IntKind) {
		return Array{ElemType: Float{Width: 64}, Rank: leftArr.Rank}
	}

	ce := &token.CompileError{
		Token: tok,
		Msg:   fmt.Sprintf("cannot concatenate arrays with incompatible element types: %s and %s", leftElemType.String(), rightElemType.String()),
	}
	ts.Errors = append(ts.Errors, ce)
	return Unresolved{}
}

func (ts *TypeSolver) trackUnresolvedAssignment(name string, expr ast.Expression, exprOutIdx int, t Type) {
	pending := pendingAssignment{
		funcNameMangled: ts.FuncNameMangled,
		name:            name,
		expr:            expr,
		exprOutIdx:      exprOutIdx,
	}
	if IsFullyResolvedType(t) {
		delete(ts.PendingAssignments, pending)
		return
	}
	ts.PendingAssignments[pending] = struct{}{}
}

// appendUses appends one occurrence s to out, respecting the policy:
// - Identifiers (named ranges): dedupe by name (first one wins)
// - Range literals: keep every occurrence
// 'seen' tracks which identifier names we've already added.
func appendUses(out []*RangeInfo, ri *RangeInfo, seen map[string]struct{}) []*RangeInfo {
	if _, ok := seen[ri.Name]; ok {
		return out
	}
	seen[ri.Name] = struct{}{}
	return append(out, ri)
}

// mergeUses merges two ordered occurrence lists, preserving order,
// deduping identifiers by name, and keeping all literal occurrences.
func mergeUses(a, b []*RangeInfo) []*RangeInfo {
	out := []*RangeInfo{}
	seen := make(map[string]struct{}) // identifier names we've already added

	for _, e := range a {
		out = appendUses(out, e, seen)
	}
	for _, e := range b {
		out = appendUses(out, e, seen)
	}
	return out
}

func conditionRanges(cache map[ExprKey]*ExprInfo, mangled string, conditions []ast.Expression) []*RangeInfo {
	var ranges []*RangeInfo
	for _, condition := range conditions {
		ranges = mergeUses(ranges, cache[key(mangled, condition)].Ranges)
	}
	return ranges
}

// HandleRanges processes expressions to identify and rewrite range literals for loop generation.
// It traverses the AST, replacing range literals with temporary identifiers and collecting
// range information for later compilation into loops.
func (ts *TypeSolver) HandleRanges(e ast.Expression) (ranges []*RangeInfo, rew ast.Expression) {
	rew = e
	switch t := e.(type) {
	case *ast.RangeLiteral:
		return ts.HandleRangeLiteral(t)
	case *ast.ArrayLiteral:
		return ts.HandleArrayLiteralRanges(t)
	case *ast.ArrayRangeExpression:
		return ts.HandleArrayRangeExpression(t)
	case *ast.InfixExpression:
		return ts.HandleInfixRanges(t)
	case *ast.PrefixExpression:
		return ts.HandlePrefixRanges(t)
	case *ast.DotExpression:
		return ts.HandleDotRanges(t)
	case *ast.CallExpression:
		return ts.HandleCallRanges(t)
	case *ast.Identifier:
		return ts.HandleIdentifierRanges(t)
	case *ast.StringLiteral:
		return ts.HandleStringLiteralRanges(t)
	default:
		return
	}
}

// HandleRangeLiteral processes range literal expressions, converting them to temporary
// identifiers for use in loop generation.
func (ts *TypeSolver) HandleRangeLiteral(rangeLit *ast.RangeLiteral) (ranges []*RangeInfo, rew ast.Expression) {
	iter := freshCompilerIdentifier(tsPrefix, "iter", &ts.TmpCounter)
	iter.Token = rangeLit.Tok()
	ri := &RangeInfo{
		Name:     iter.Value,
		RangeLit: rangeLit,
	}
	ranges = []*RangeInfo{ri}
	rew = iter

	info := ts.ExprCache[key(ts.FuncNameMangled, rangeLit)]
	info.Ranges = append([]*RangeInfo(nil), ranges...)
	info.Rewrite = rew
	// Lowering reads the facts of every node in a rewrite: the iterator is the
	// scalar each iteration binds.
	ts.ExprCache[key(ts.FuncNameMangled, iter)] = &ExprInfo{OutTypes: []Type{I64}, ExprLen: 1}
	return
}

func cloneArrayIndices(indices map[string][]int) map[string][]int {
	if len(indices) == 0 {
		return nil
	}
	out := make(map[string][]int, len(indices))
	for name, idxs := range indices {
		copyIdxs := make([]int, len(idxs))
		copy(copyIdxs, idxs)
		out[name] = copyIdxs
	}
	return out
}

func (ts *TypeSolver) HandleArrayLiteralRanges(al *ast.ArrayLiteral) ([]*RangeInfo, ast.Expression) {
	info := ts.ExprCache[key(ts.FuncNameMangled, al)]

	// Only inline literals act as collectors. Block rows describe a statically
	// rectangular array or table even when the block contains a single row.
	if !isInlineArrayCollector(al) {
		info.Ranges = nil
		info.CollectRanges = nil
		info.Rewrite = al
		return nil, al
	}

	row := al.Rows[0]
	var ranges []*RangeInfo
	changed := false
	newRow := make([]ast.Expression, len(row))
	for i, cell := range row {
		// Cells always iterate to extract ranges and create scalars
		cellRanges, cellRew := ts.HandleRanges(cell)
		ranges = mergeUses(ranges, cellRanges)
		newRow[i] = cellRew
		if cellRew != cell {
			changed = true
		}
	}

	rew := ast.Expression(al)
	if changed {
		newLit := &ast.ArrayLiteral{
			Token:   al.Token,
			Block:   al.Block,
			Headers: append([]string(nil), al.Headers...),
			Rows:    [][]ast.Expression{newRow},
			Indices: cloneArrayIndices(al.Indices),
		}
		infoCopy := &ExprInfo{
			OutTypes:      info.OutTypes,
			ExprLen:       info.ExprLen,
			CollectRanges: append([]*RangeInfo(nil), ranges...),
			Rewrite:       newLit,
		}
		ts.ExprCache[key(ts.FuncNameMangled, newLit)] = infoCopy
		rew = newLit
	}

	info.Ranges = nil
	info.CollectRanges = ranges
	info.HasRanges = false
	info.Rewrite = rew

	return nil, rew
}

func (ts *TypeSolver) HandleArrayRangeExpression(ar *ast.ArrayRangeExpression) (ranges []*RangeInfo, rew ast.Expression) {
	info := ts.ExprCache[key(ts.FuncNameMangled, ar)]

	arrRanges, arrRew := ts.HandleRanges(ar.Array)
	idxRanges, rangeRew := ts.HandleRanges(ar.Range)

	ranges = mergeUses(arrRanges, idxRanges)

	rew = ar
	if arrRew != ar.Array || rangeRew != ar.Range {
		newExpr := &ast.ArrayRangeExpression{Token: ar.Token, Array: arrRew, Range: rangeRew}
		ts.ExprCache[key(ts.FuncNameMangled, newExpr)] = &ExprInfo{
			OutTypes: info.OutTypes,
			ExprLen:  info.ExprLen,
			Ranges:   append([]*RangeInfo(nil), ranges...),
		}
		rew = newExpr
	}

	info.Ranges = ranges
	info.Rewrite = rew

	return ranges, rew
}

// HandleInfixRanges processes infix expressions, recursively handling both operands
// and tracking whether each side contains ranges for optimization decisions.
func (ts *TypeSolver) HandleInfixRanges(infix *ast.InfixExpression) (ranges []*RangeInfo, rew ast.Expression) {
	lRanges, l := ts.HandleRanges(infix.Left)
	rRanges, r := ts.HandleRanges(infix.Right)
	ranges = mergeUses(lRanges, rRanges)

	if l == infix.Left && r == infix.Right {
		rew = infix
	} else {
		cp := *infix
		cp.Left, cp.Right = l, r
		rew = &cp
		// Create a simple ExprCache entry for the rewritten expression
		// It should have no ranges since temporary iterators are scalars
		originalInfo := ts.ExprCache[key(ts.FuncNameMangled, infix)]
		ts.ExprCache[key(ts.FuncNameMangled, rew.(*ast.InfixExpression))] = &ExprInfo{
			OutTypes:     append([]Type(nil), originalInfo.OutTypes...), // Same output types as original
			ExprLen:      originalInfo.ExprLen,
			HasRanges:    false, // Rewritten operands are scalarized
			LoopInside:   originalInfo.LoopInside,
			CompareModes: append([]CondMode(nil), originalInfo.CompareModes...), // Preserve cond lowering mode
			Ranges:       nil,                                                   // No ranges for rewritten expressions
		}
	}

	info := ts.ExprCache[key(ts.FuncNameMangled, infix)]
	info.Ranges = ranges
	info.Rewrite = rew
	return
}

// HandlePrefixRanges processes prefix expressions, handling the operand and preserving
// the prefix operator while rewriting any contained ranges.
func (ts *TypeSolver) HandlePrefixRanges(prefix *ast.PrefixExpression) (ranges []*RangeInfo, rew ast.Expression) {
	ranges, r := ts.HandleRanges(prefix.Right)

	if r == prefix.Right {
		rew = prefix
	} else {
		cp := *prefix
		cp.Right = r
		rew = &cp
		originalInfo := ts.ExprCache[key(ts.FuncNameMangled, prefix)]
		ts.ExprCache[key(ts.FuncNameMangled, rew.(*ast.PrefixExpression))] = &ExprInfo{
			OutTypes:     append([]Type(nil), originalInfo.OutTypes...),
			ExprLen:      originalInfo.ExprLen,
			HasRanges:    false, // Rewritten operand is scalarized
			LoopInside:   originalInfo.LoopInside,
			CompareModes: append([]CondMode(nil), originalInfo.CompareModes...),
			Ranges:       nil,
		}
	}

	info := ts.ExprCache[key(ts.FuncNameMangled, prefix)]
	info.Ranges = ranges
	info.Rewrite = rew
	return
}

// HandleDotRanges walks a field read's receiver as HandlePrefixRanges walks
// its operand: the receiver's ranges drive the read.
func (ts *TypeSolver) HandleDotRanges(dot *ast.DotExpression) (ranges []*RangeInfo, rew ast.Expression) {
	ranges, left := ts.HandleRanges(dot.Left)
	info := ts.ExprCache[key(ts.FuncNameMangled, dot)]

	rew = dot
	if left != dot.Left {
		cp := *dot
		cp.Left = left
		rew = &cp
		ts.ExprCache[key(ts.FuncNameMangled, rew)] = &ExprInfo{
			OutTypes: append([]Type(nil), info.OutTypes...),
			ExprLen:  info.ExprLen,
		}
	}

	info.Ranges = ranges
	info.Rewrite = rew
	return
}

// collectExprRanges processes a list of expressions, collecting their ranges
// and building rewritten expressions. Returns the merged ranges, rewritten
// expressions, and whether any expression was changed.
func (ts *TypeSolver) collectExprRanges(exprs []ast.Expression) (ranges []*RangeInfo, rewrites []ast.Expression, changed bool) {
	rewrites = make([]ast.Expression, len(exprs))
	for i, e := range exprs {
		eRanges, e2 := ts.HandleRanges(e)
		rewrites[i] = e2
		changed = changed || (e2 != e)
		ranges = mergeUses(ranges, eRanges)
	}
	return
}

// HandleCallRanges processes function call expressions, handling all arguments
// and merging their range information for proper loop generation.
func (ts *TypeSolver) HandleCallRanges(call *ast.CallExpression) (ranges []*RangeInfo, rew ast.Expression) {
	var args []ast.Expression
	var changed bool
	// Print is a sink rather than an operation, so its bare descriptor
	// arguments print as values and must not be rewritten into loop iterators.
	if call.Function.Value == Print {
		ranges, args, changed = ts.collectPrintArgRanges(call.Arguments)
	} else {
		ranges, args, changed = ts.collectExprRanges(call.Arguments)
	}
	info := ts.ExprCache[key(ts.FuncNameMangled, call)]

	// A surrounding collector consumes these ranges and invokes the call once
	// per scalar yield, so that scalar callee variant must exist even though the
	// immediate call selected a range specialization. Promoting an argument to
	// an internal ArrayRange changes the mangled name without rewriting the
	// argument list, so this cannot be gated on a syntactic rewrite. LoopInside
	// is true for any ordinary call, so require ranges to reach only collectors.
	if _, builtin := Builtins[call.Function.Value]; len(ranges) > 0 && info.LoopInside && !builtin {
		ts.ensureScalarCallVariant(call, info)
	}

	if !changed {
		info.Ranges = ranges
		info.Rewrite = call
		return ranges, call
	}

	cp := *call
	cp.Arguments = args
	rew = &cp
	// Cache the rewritten expression with no ranges (ranges have been extracted)
	ts.ExprCache[key(ts.FuncNameMangled, rew.(*ast.CallExpression))] = &ExprInfo{
		OutTypes:             info.OutTypes,
		ExprLen:              info.ExprLen,
		Ranges:               nil,
		LoopInside:           info.LoopInside,
		CallParamTypes:       append([]Type(nil), info.ScalarCallParamTypes...),
		ScalarCallParamTypes: append([]Type(nil), info.ScalarCallParamTypes...),
	}
	info.Ranges = ranges
	info.Rewrite = rew
	return
}

// collectPrintArgRanges keeps bare Range descriptors out of the ordinary
// argument pass until sibling drivers are known. Every other argument uses
// collectExprRanges exactly as it does for an ordinary call. A bare descriptor
// whose name a sibling binds then joins that driver; any other bare descriptor
// keeps its original expression and prints as a value.
func (ts *TypeSolver) collectPrintArgRanges(exprs []ast.Expression) (ranges []*RangeInfo, args []ast.Expression, changed bool) {
	args = append([]ast.Expression(nil), exprs...)

	var ordinaryArgs []ast.Expression
	var ordinaryIndexes []int
	for i, arg := range exprs {
		if ts.bareRangeDescriptorArg(arg) {
			continue
		}
		ordinaryArgs = append(ordinaryArgs, arg)
		ordinaryIndexes = append(ordinaryIndexes, i)
	}

	ranges, rewrites, changed := ts.collectExprRanges(ordinaryArgs)
	for i, argIndex := range ordinaryIndexes {
		args[argIndex] = rewrites[i]
	}

	for i, arg := range exprs {
		if !ts.bareRangeDescriptorArg(arg) {
			continue
		}
		if ident, ok := arg.(*ast.Identifier); ok && rangeDriverNamed(ranges, ident.Value) {
			argRanges, rew := ts.HandleRanges(arg)
			args[i] = rew
			changed = changed || rew != arg
			ranges = mergeUses(ranges, argRanges)
			continue
		}
		info := ts.ExprCache[key(ts.FuncNameMangled, arg)]
		info.Ranges = nil
		info.HasRanges = false
		info.Rewrite = nil
	}
	return ranges, args, changed
}

// bareRangeDescriptorArg reports whether a print argument is a complete Range
// descriptor: a range literal or a name bound to a Range.
func (ts *TypeSolver) bareRangeDescriptorArg(arg ast.Expression) bool {
	switch a := arg.(type) {
	case *ast.RangeLiteral:
		return true
	case *ast.Identifier:
		typ, ok := ts.GetIdentifier(a.Value)
		return ok && typ.Kind() == RangeKind
	}
	return false
}

// isBareRangeExpr reports whether expr is a driver that a function can consume
// through a range-specialized variant. A ranged array access is eligible only
// while it is an immediate call argument; collectCallArgs gives that call site
// an internal ArrayRange type without exposing it to other expression roots.
// dests are the bindings that call writes.
func (ts *TypeSolver) isBareRangeExpr(expr ast.Expression, dests []string) bool {
	switch e := expr.(type) {
	case *ast.Identifier, *ast.RangeLiteral:
		return true
	case *ast.ArrayRangeExpression:
		_, _, ok := ts.callScopedArrayRangeType(e, dests)
		return ok
	default:
		return false
	}
}

// HandleIdentifierRanges processes identifier expressions, detecting if they
// refer to range-typed variables and including them in range tracking. The
// enclosing context decides whether that occurrence consumes the driver or a
// complete assignment copies the descriptor.
func (ts *TypeSolver) HandleIdentifierRanges(ident *ast.Identifier) (ranges []*RangeInfo, rew ast.Expression) {
	typ, ok := ts.GetIdentifier(ident.Value)
	if ok && typ.Kind() == RangeKind {
		ri := &RangeInfo{
			Name:     ident.Value,
			RangeLit: nil,
		}
		ranges = []*RangeInfo{ri}
		info := ts.ExprCache[key(ts.FuncNameMangled, ident)]
		info.Ranges = append([]*RangeInfo(nil), ranges...)
		info.Rewrite = ident
	}
	rew = ident
	return
}

// HandleStringLiteralRanges exposes named Range dependencies hidden inside
// formatting markers so interpolation follows the same driver semantics as an
// ordinary identifier expression.
func (ts *TypeSolver) HandleStringLiteralRanges(lit *ast.StringLiteral) (ranges []*RangeInfo, rew ast.Expression) {
	ranges = ts.formatRanges(lit)
	info := ts.ExprCache[key(ts.FuncNameMangled, lit)]
	info.Ranges = append([]*RangeInfo(nil), ranges...)
	info.HasRanges = len(ranges) > 0
	info.Rewrite = lit
	return ranges, lit
}

// formatRanges returns the ranges lit's format specifiers name. A main marker
// formats its value, so a bare Range there stays a descriptor. Width and
// precision operands are consumed as numbers, which makes a named Range in a
// specifier an iteration driver.
func (ts *TypeSolver) formatRanges(lit *ast.StringLiteral) []*RangeInfo {
	var ranges []*RangeInfo
	_, specs := formatMarkerIdentifiers(lit.Token.Literal, ts.isDefined)
	for _, name := range specs {
		typ, ok := ts.GetIdentifier(name)
		if !ok || typ.Kind() != RangeKind {
			continue
		}
		ranges = mergeUses(ranges, []*RangeInfo{{Name: name}})
	}
	return ranges
}

func rangeDriverNamed(ranges []*RangeInfo, name string) bool {
	for _, ri := range ranges {
		if ri.RangeLit == nil && ri.Name == name {
			return true
		}
	}
	return false
}

// resolveBareRangeAssignment settles a bare range value at an assignment root.
// Without a gate, a range literal constructs the descriptor and a range name
// copies it (`r = 0:n`, `copy = r`). Under a gate the value is a computation
// like any other: the range iterates and the assignment keeps its final
// element (`last = n > 0 r`).
func (ts *TypeSolver) resolveBareRangeAssignment(expr ast.Expression, types []Type, gated bool) {
	if len(types) != 1 {
		return
	}

	rangeType, ok := types[0].(Range)
	if !ok {
		return
	}

	switch expr.(type) {
	case *ast.Identifier, *ast.RangeLiteral:
	default:
		return
	}

	info := ts.ExprCache[key(ts.FuncNameMangled, expr)]
	if !gated {
		info.Ranges = nil
		info.HasRanges = false
		info.Rewrite = nil
		return
	}
	info.HasRanges = true
	types[0] = rangeType.Iter
	info.OutTypes[0] = rangeType.Iter
}

func (ts *TypeSolver) TypeStatement(stmt ast.Statement) {
	switch s := stmt.(type) {
	case *ast.LetStatement:
		ts.TypeLetStatement(s)
	case *ast.PrintStatement:
		ts.TypePrintStatement(s)
	default:
		panic(fmt.Sprintf("Cannot infer types for statement type %T", s))
	}
}

// Solve infers the script and its reachable specialization closure. A
// TypeSolver is single-use.
func (ts *TypeSolver) Solve() {
	program := ts.ScriptCompiler.Program
	oldErrs := len(ts.Errors)
	initialScope := ts.Scopes[0]

	// A later assignment can widen the storage read by an earlier call.
	// Rebuild source-order facts until those call signatures match the slots.
	for {
		ts.Scopes[0] = Scope[Type]{
			Elems:        maps.Clone(initialScope.Elems),
			BindingOrder: slices.Clone(initialScope.BindingOrder),
			ScopeKind:    initialScope.ScopeKind,
		}
		revision := ts.storageRevision

		for _, stmt := range program.Statements {
			ts.TypeStatement(stmt)
			if len(ts.Errors) > oldErrs {
				return
			}
		}
		if revision == ts.storageRevision {
			break
		}
	}

	for pending := range ts.PendingAssignments {
		// Intentional: only report unresolved bindings for script scope.
		// Function-scope unresolved types may be resolved later when that function
		// is reached by a concrete script-level call.
		if pending.funcNameMangled != ts.ScriptCompiler.ScriptMangled {
			continue
		}
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: pending.expr.Tok(),
			Msg:   fmt.Sprintf("type for %q could not be resolved", pending.name),
		})
	}
	if len(ts.Errors) == 0 {
		ts.deriveScriptEffects()
	}
}

// TypePrintStatement types a print in value position: a comparison yields its
// LHS (not a boolean), ||/&& gate and fall back, and the line prints only
// when every conditional argument yields — print is the target-less case of
// propagation, so a failed condition prints nothing. The explicit boolean
// spelling is `cond && 1 || 0`.
func (ts *TypeSolver) TypePrintStatement(stmt *ast.PrintStatement) {
	savedInValueExpr := ts.InValueExpr
	ts.InValueExpr = true
	defer func() { ts.InValueExpr = savedInValueExpr }()

	ts.typeRootExpression(stmt.Expression, false)
}

// ensureScalarCallVariant ensures the scalar variant of a function exists.
// This is needed when a call with LoopInside=true (e.g., Square(m) where m is a bare range)
// is inside a print statement that iterates - at compile time, ranges are shadowed with scalars.
func (ts *TypeSolver) ensureScalarCallVariant(ce *ast.CallExpression, info *ExprInfo) {
	if _, builtin := Builtins[ce.Function.Value]; builtin {
		return
	}

	scalarArgs := slices.Clone(info.ScalarCallParamTypes)
	template, mangled, ok := ts.lookupCallTemplate(ce, scalarArgs)
	if !ok {
		return
	}
	primary := Mangle(ts.ScriptCompiler.Compiler.MangledPath, ce.Function.Value, info.CallParamTypes)
	if mangled == primary {
		return
	}

	ts.InferFuncTypes(ce, scalarArgs, mangled, template)
	if _, ensured := ts.ScriptCompiler.Compiler.FuncCache[mangled]; ensured {
		info.ScalarCallVariantEnsured = true
	}
}

// isRangeDriverCond reports a statement condition that only drives the
// statement's loop: a bare range, which holds nothing to test.
func (ts *TypeSolver) isRangeDriverCond(expr ast.Expression) bool {
	switch expr.(type) {
	case *ast.Identifier, *ast.RangeLiteral:
		return len(ts.ExprCache[key(ts.FuncNameMangled, expr)].Ranges) > 0
	default:
		return false
	}
}

// isSelectionDriver reports a statement condition that selects by a bare range
// from an array that drives no range. It drives the statement's loop and, as a
// read, also guards each iteration by whether its point exists.
func (ts *TypeSolver) isSelectionDriver(expr ast.Expression) bool {
	sel, isSelection := expr.(*ast.ArrayRangeExpression)
	if !isSelection || len(ts.ExprCache[key(ts.FuncNameMangled, expr)].Ranges) == 0 {
		return false
	}

	arrInfo := ts.ExprCache[key(ts.FuncNameMangled, sel.Array)]
	return !arrInfo.HasRangeDrivers() && ts.isBareRangeExpr(sel.Range, nil)
}

// treeCanFail reports whether a value-position expression can propagate a
// failed yield to its parent, asking nodeFails to classify each node. An array
// literal settles a failed cell locally, a range literal a failed bound with
// its range, and a || fails only when its final fallback does.
func treeCanFail(expr ast.Expression, nodeFails func(ast.Expression) bool) bool {
	switch expr.(type) {
	case *ast.ArrayLiteral, *ast.RangeLiteral:
		return false
	}
	if infix, ok := ast.IsLogicalOr(expr); ok {
		return treeCanFail(infix.Right, nodeFails)
	}
	if nodeFails(expr) {
		return true
	}
	for _, child := range ast.ExprChildren(expr) {
		if treeCanFail(child, nodeFails) {
			return true
		}
	}
	return false
}

// expressionCanFail gates the diagnostics that need an operand able to fail.
// A node whose type a later pass can still settle counts as able to fail: it
// may yet become a comparison, and the settling pass judges it fully typed.
func (ts *TypeSolver) expressionCanFail(expr ast.Expression) bool {
	return treeCanFail(expr, ts.nodeMayFail)
}

// nodeMayFail classifies one node for the solver: a scalar comparison or a
// gating && in value position, or an index read without a range, which fails
// where its index is out of bounds.
func (ts *TypeSolver) nodeMayFail(expr ast.Expression) bool {
	info := ts.ExprCache[key(ts.FuncNameMangled, expr)]
	if info.HasCondScalar() || info.HasCondAnd() || ts.unrangedRead(expr) {
		return true
	}
	return slices.ContainsFunc(info.OutTypes, ts.awaitingType)
}

// awaitingType reports whether a check of an operand typed t must wait. In a
// function body, a type unresolved in whole or in part can come from a
// recursive call's result, which a later pass types. A type that never
// resolves fails convergence instead.
func (ts *TypeSolver) awaitingType(t Type) bool {
	return ts.FuncNameMangled != ts.ScriptCompiler.ScriptMangled && !IsFullyResolvedType(t)
}

// pendingOperand reports whether an operator has no type to check for an
// operand yet: it is unresolved, or awaiting part of its type.
func (ts *TypeSolver) pendingOperand(t Type) bool {
	return t.Kind() == UnresolvedKind || ts.awaitingType(t)
}

func (ts *TypeSolver) validateStatementCondition(expr ast.Expression, condTypes []Type) {
	// Defer until the operand types resolve (an unresolved cell may still become a
	// comparison during fixpoint iteration).
	if !typesResolved(condTypes) {
		return
	}

	// A multi-cell comparison (Pair > Pair) gates on the cell-wise conjunction,
	// like a single comparison; it is accepted by the expressionCanFail check
	// below. Every cell must be a scalar: an array cell is a mask (an array
	// value, not a boolean), which gate lowering would silently drop (it ANDs
	// only scalar cells), so reject a condition with any array cell — not just
	// the first.
	condType := condTypes[0]
	if anyArrayCell(condTypes) {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: expr.Tok(),
			Msg:   "statement condition must produce a scalar value, not an array",
		})
		return
	}

	info := ts.ExprCache[key(ts.FuncNameMangled, expr)]
	info.RangeDriverCond = ts.isRangeDriverCond(expr)
	if info.RangeDriverCond || ts.isSelectionDriver(expr) {
		return
	}

	// In value context a comparison yields its LHS (so the condition's type is the
	// operand type, not i1); it gates as long as it can fail, as a read can where
	// its index is out of bounds ("did the value-position expression yield?").
	if ts.expressionCanFail(expr) {
		return
	}

	// A condition that carries a comparison but can never fail (an unconditional
	// || fallback like `a > 0 || b`, which always yields b) does not gate.
	if info.HasCondExpr() {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: expr.Tok(),
			Msg:   "statement condition can never fail (its || fallback always yields a value)",
		})
		return
	}

	ts.Errors = append(ts.Errors, &token.CompileError{
		Token: expr.Tok(),
		Msg:   fmt.Sprintf("statement condition must be a comparison, an index read or a bare range/array-selection driver, got %s", condType),
	})
}

// mergeCondRangesIntoValue merges condition ranges into a value expression's
// ExprInfo so ranged statement conditions can drive per-iteration RHS lowering.
// Bare Range assignments have already been classified as descriptor copies or
// reads of a driver bound by this statement. Array indexing is element-typed in
// every context. Array literals still control accumulation; non-literal values
// remain last-value-wins.
func (ts *TypeSolver) mergeCondRangesIntoValue(expr ast.Expression, condRanges []*RangeInfo) {
	if len(condRanges) == 0 {
		return
	}

	info := ts.ExprCache[key(ts.FuncNameMangled, expr)]
	info.Ranges = mergeUses(condRanges, info.Ranges)
	info.HasRanges = true
}

func (ts *TypeSolver) TypeLetStatement(stmt *ast.LetStatement) {
	savedInValueExpr := ts.InValueExpr
	defer func() { ts.InValueExpr = savedInValueExpr }()

	// Type conditions in value context, like the values: a comparison yields its
	// LHS and chains (so `i > 2 < 8` works), and the gate is the conjunction of
	// those comparisons ("did the value-position expression yield?"). One
	// comparison rule everywhere; the gate collapse to i1 happens at lowering.
	ts.InValueExpr = true
	for _, expr := range stmt.Condition {
		condTypes := ts.typeRootExpression(expr, true)
		ts.validateStatementCondition(expr, condTypes)
	}

	condRanges := conditionRanges(ts.ExprCache, ts.FuncNameMangled, stmt.Condition)

	// type values in value-expression context (comparisons become conditional extractors)
	ts.InValueExpr = true
	types := []Type{}
	exprRefs := make([]ast.Expression, 0, len(stmt.Name))
	exprIdxs := make([]int, 0, len(stmt.Name))
	vars := ts.ScriptCompiler.Compiler.FuncCache[ts.FuncNameMangled].Vars
	for _, expr := range stmt.Value {
		if ce, ok := expr.(*ast.CallExpression); ok {
			ts.callDests[ce] = stmt.Name[min(len(types), len(stmt.Name)):]
		}
		exprTypes := ts.typeRootExpression(expr, false)
		ts.resolveBareRangeAssignment(expr, exprTypes, len(stmt.Condition) > 0)
		ts.mergeCondRangesIntoValue(expr, condRanges)
		// A target copies or takes over a binding's stored value, so it stores
		// what that binding stores.
		exprTypes = yieldedStorage(ts.ExprCache, ts.FuncNameMangled, vars, expr, exprTypes)
		for idx := range exprTypes {
			types = append(types, exprTypes[idx])
			exprRefs = append(exprRefs, expr)
			exprIdxs = append(exprIdxs, idx)
		}
	}

	if len(stmt.Name) != len(types) {
		ts.rejectAssignmentCount(stmt, len(types))
		return
	}

	trueValues := make(map[string]Type)
	for i, ident := range stmt.Name {
		// A blank slot is a sink: it takes the RHS type for arity but binds
		// nothing, so it never accumulates a type to collide with a later
		// blank at a different type.
		if isDiscard(ident) {
			continue
		}

		newType := types[i]
		ts.trackUnresolvedAssignment(ident.Value, exprRefs[i], exprIdxs[i], newType)

		typ, exists := Get(ts.Scopes, ident.Value)
		if !exists {
			trueValues[ident.Value] = ts.resolveBindingSlotType(ident.Value, Unresolved{}, newType)
			continue
		}

		// Existing bindings with unresolved RHS are left as-is.
		// Use deep resolution so container types (e.g. arrays with unresolved
		// element types) are also treated as unresolved.
		if !IsFullyResolvedType(newType) {
			continue
		}

		if !bindingSlotCompatible(typ, newType) {
			ce := &token.CompileError{
				Token: ident.Token,
				Msg:   fmt.Sprintf("cannot reassign type to identifier. Old Type: %s. New Type: %s. Identifier %q", typ, newType, ident.Token.Literal),
			}
			ts.Errors = append(ts.Errors, ce)
			return
		}
		trueValues[ident.Value] = ts.resolveBindingSlotType(ident.Value, typ, newType)
	}

	for _, ident := range stmt.Name {
		if isDiscard(ident) {
			continue
		}
		if typ, exists := trueValues[ident.Value]; exists {
			Put(ts.Scopes, ident.Value, typ)
		}
	}
}

// rejectAssignmentCount reports an assignment whose values do not fill its
// targets, unless a value's count is invalid: that value's error is reported
// where it arose.
func (ts *TypeSolver) rejectAssignmentCount(stmt *ast.LetStatement, count int) {
	if slices.ContainsFunc(stmt.Value, ts.countInvalid) {
		return
	}

	ts.Errors = append(ts.Errors, &token.CompileError{
		Token: stmt.Token,
		Msg:   assignmentMismatch(len(stmt.Name), count),
	})
}

// TypeArrayExpression classifies bracket literals as rectangular arrays or
// tables. Inline literals contribute one array axis; block literals contribute
// row and column axes; nested array-valued cells contribute their own axes.
func (ts *TypeSolver) TypeArrayExpression(al *ast.ArrayLiteral) []Type {
	if len(al.Headers) == 0 && len(al.Rows) == 0 {
		return ts.typeEmptyArrayLiteral(al)
	}

	if len(al.Headers) > 0 {
		return ts.typeTableLiteral(al)
	}

	cellTypes, valid := ts.typeBracketLiteralCells(al)
	if !valid {
		return ts.cacheInvalidBracketLiteral(al)
	}

	hasArrayCells := false
	hasScalarCells := false
	for rowIndex, row := range cellTypes {
		for colIndex, cellType := range row {
			cell := al.Rows[rowIndex][colIndex]
			if al.Block && ts.ExprCache[key(ts.FuncNameMangled, cell)].HasRanges {
				ts.Errors = append(ts.Errors, &token.CompileError{
					Token: cell.Tok(),
					Msg:   "multidimensional array rows require statically sized cells",
				})
			}
			if cellType.Kind() == ArrayKind {
				hasArrayCells = true
			} else {
				hasScalarCells = true
			}
		}
	}

	if hasArrayCells && hasScalarCells {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: al.Tok(),
			Msg:   "cannot mix scalar and array-valued cells in the same array literal",
		})
		return ts.cacheInvalidBracketLiteral(al)
	}
	if hasArrayCells {
		return ts.typeStackedArrayLiteral(al, cellTypes)
	}
	return ts.typeScalarBracketLiteral(al, cellTypes)
}

// typeEmptyArrayLiteral types an empty array by its sample, which stands for
// one element: an array sample adds its rank to the literal's layout axes.
func (ts *TypeSolver) typeEmptyArrayLiteral(al *ast.ArrayLiteral) []Type {
	sample := al.Sample
	sampleType := ts.TypeExpression(sample, false)[0]
	if ts.pendingOperand(sampleType) {
		return ts.cacheInvalidBracketLiteral(al)
	}

	shape := arrayLiteralLayoutShape(al)
	if arr, ok := sampleType.(Array); ok {
		shape = append(shape, make([]uint64, arr.Rank)...)
		return ts.cacheArrayLiteralType(al, Array{ElemType: arr.ElemType, Rank: len(shape)}, shape)
	}
	if sampleType.Kind() == StrKind {
		sampleType = StrH{}
	}
	if !allowedCollectionElement(sampleType) {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: sample.Tok(),
			Msg:   fmt.Sprintf("an array cannot hold %s", sampleType),
		})
		return ts.cacheInvalidBracketLiteral(al)
	}
	return ts.cacheArrayLiteralType(al, Array{ElemType: sampleType, Rank: len(shape)}, shape)
}

func (ts *TypeSolver) cacheArrayLiteralType(al *ast.ArrayLiteral, arr Array, shape []uint64) []Type {
	if arr.Rank > MaxArrayRank {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: al.Tok(),
			Msg:   fmt.Sprintf("array rank %d exceeds the current compiler limit of %d", arr.Rank, MaxArrayRank),
		})
		return ts.cacheInvalidBracketLiteral(al)
	}
	types := []Type{arr}
	ts.ExprCache[key(ts.FuncNameMangled, al)] = &ExprInfo{
		OutTypes:   types,
		ExprLen:    1,
		HasRanges:  false,
		ArrayShape: slices.Clone(shape),
	}
	return types
}

func (ts *TypeSolver) cacheInvalidBracketLiteral(al *ast.ArrayLiteral) []Type {
	types := []Type{Unresolved{}}
	ts.ExprCache[key(ts.FuncNameMangled, al)] = &ExprInfo{OutTypes: types, ExprLen: 1}
	return types
}

func (ts *TypeSolver) typeBracketLiteralCells(al *ast.ArrayLiteral) ([][]Type, bool) {
	cellTypes := make([][]Type, len(al.Rows))
	valid := true
	for rowIndex, row := range al.Rows {
		cellTypes[rowIndex] = make([]Type, len(row))
		for colIndex, cell := range row {
			cellType, ok := ts.typeCell(cell, al.Tok())
			cellTypes[rowIndex][colIndex] = cellType
			valid = valid && ok
		}
	}
	return cellTypes, valid
}

func (ts *TypeSolver) typeScalarBracketLiteral(al *ast.ArrayLiteral, cellTypes [][]Type) []Type {
	if !al.Block {
		elemType := Type(Unresolved{})
		layoutShape := arrayLiteralLayoutShape(al)
		shape := layoutShape
		for col, cellType := range cellTypes[0] {
			elemType = ts.mergeColType(elemType, cellType, col, al.Tok())
			if ts.ExprCache[key(ts.FuncNameMangled, al.Rows[0][col])].HasRanges {
				shape = nil
			}
		}
		return ts.cacheArrayLiteralType(al, Array{ElemType: elemType, Rank: len(layoutShape)}, shape)
	}

	numCols := len(al.Rows[0])
	if !ts.validateBracketLiteralShape(al, numCols) {
		return ts.cacheInvalidBracketLiteral(al)
	}

	colTypes := ts.initColTypes(numCols)
	for _, row := range cellTypes {
		for col, cellType := range row {
			colTypes[col] = ts.mergeColType(colTypes[col], cellType, col, al.Tok())
		}
	}

	if elemType, ok := commonArrayElemType(colTypes); ok {
		shape := arrayLiteralLayoutShape(al)
		return ts.cacheArrayLiteralType(al, Array{ElemType: elemType, Rank: len(shape)}, shape)
	}

	return ts.cacheTableLiteralType(al, colTypes)
}

func (ts *TypeSolver) typeStackedArrayLiteral(al *ast.ArrayLiteral, cellTypes [][]Type) []Type {
	numCols := len(al.Rows[0])
	if !ts.validateBracketLiteralShape(al, numCols) {
		return ts.cacheInvalidBracketLiteral(al)
	}

	children := make([]ast.Expression, 0)
	childTypes := make([]Array, 0)
	for rowIndex, row := range cellTypes {
		for colIndex, cellType := range row {
			child := al.Rows[rowIndex][colIndex]
			children = append(children, child)
			childTypes = append(childTypes, cellType.(Array))
		}
	}

	first := childTypes[0]
	elemType := Type(Unresolved{})
	var childShape []uint64
	shapeKnown := true
	for i, childType := range childTypes {
		if childType.Rank != first.Rank {
			ts.Errors = append(ts.Errors, &token.CompileError{
				Token: children[i].Tok(),
				Msg:   fmt.Sprintf("cannot stack rank-%d and rank-%d arrays", first.Rank, childType.Rank),
			})
			continue
		}

		elemType = ts.mergeColType(elemType, childType.ElemType, 0, al.Tok())
		shape := ts.ExprCache[key(ts.FuncNameMangled, children[i])].ArrayShape
		if shape == nil {
			shapeKnown = false
			continue
		}
		if childShape == nil {
			childShape = slices.Clone(shape)
			continue
		}
		if !slices.Equal(childShape, shape) {
			ts.Errors = append(ts.Errors, &token.CompileError{
				Token: children[i].Tok(),
				Msg:   fmt.Sprintf("cannot stack arrays with shapes %v and %v", childShape, shape),
			})
		}
	}

	layoutShape := arrayLiteralLayoutShape(al)

	var shape []uint64
	if shapeKnown && childShape != nil {
		shape = append(layoutShape, childShape...)
	}
	return ts.cacheArrayLiteralType(al, Array{ElemType: elemType, Rank: first.Rank + len(layoutShape)}, shape)
}

func (ts *TypeSolver) typeTableLiteral(al *ast.ArrayLiteral) []Type {
	numCols := ts.arrayNumCols(al)
	if !ts.validateBracketLiteralShape(al, numCols) {
		return ts.cacheInvalidBracketLiteral(al)
	}

	colTypes := ts.initColTypes(numCols)
	if len(al.Rows) == 0 {
		for col, columnType := range al.ColumnTypes {
			colTypes[col] = ts.mergeColType(colTypes[col], ts.TypeExpression(columnType, false)[0], col, columnType.Tok())
		}
		return ts.cacheTableLiteralType(al, colTypes)
	}

	pending := make([]bool, numCols)
	for _, row := range al.Rows {
		for col, cell := range row {
			errorsBefore := len(ts.Errors)
			cellType, ok := ts.typeCell(cell, al.Tok())
			if !ok {
				// A cell that reported an error is only skipped.
				if len(ts.Errors) == errorsBefore {
					pending[col] = true
				}
				continue
			}
			if ts.ExprCache[key(ts.FuncNameMangled, cell)].HasRanges {
				ts.Errors = append(ts.Errors, &token.CompileError{
					Token: cell.Tok(),
					Msg:   "table rows require statically sized cells",
				})
			}
			colTypes[col] = ts.mergeColType(colTypes[col], cellType, col, al.Tok())
		}
	}
	// Columns are typed independently: a cell awaiting its type keeps only its
	// own column pending, since the column's other cells alone could settle a
	// type that cell still changes.
	for col := range colTypes {
		if pending[col] {
			colTypes[col] = Unresolved{}
		}
	}
	return ts.cacheTableLiteralType(al, colTypes)
}

func (ts *TypeSolver) cacheTableLiteralType(al *ast.ArrayLiteral, colTypes []Type) []Type {
	columns := make([]TableColumn, len(colTypes))
	for i, elemType := range colTypes {
		name := ""
		if i < len(al.Headers) {
			name = al.Headers[i]
		}
		columns[i] = TableColumn{Name: name, ElemType: elemType}
	}

	table := Table{Columns: columns}
	ts.ExprCache[key(ts.FuncNameMangled, al)] = &ExprInfo{OutTypes: []Type{table}, ExprLen: 1}
	return []Type{table}
}

func (ts *TypeSolver) validateBracketLiteralShape(al *ast.ArrayLiteral, numCols int) bool {
	valid := true
	if len(al.Headers) > 0 {
		seen := make(map[string]struct{}, len(al.Headers))
		for _, header := range al.Headers {
			if _, exists := seen[header]; exists {
				ts.Errors = append(ts.Errors, &token.CompileError{
					Token: al.Tok(),
					Msg:   fmt.Sprintf("duplicate table column %q", header),
				})
				valid = false
			}
			seen[header] = struct{}{}
		}
	}

	for i, row := range al.Rows {
		if len(row) == numCols {
			continue
		}
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: al.Tok(),
			Msg:   fmt.Sprintf("bracket literal row %d has %d cells, expected %d", i+1, len(row), numCols),
		})
		valid = false
	}
	return valid
}

func commonArrayElemType(colTypes []Type) (Type, bool) {
	elemType := Type(Unresolved{})
	for _, colType := range colTypes {
		switch {
		case elemType.Kind() == UnresolvedKind:
			elemType = colType
		case colType.Kind() == UnresolvedKind:
			continue
		case TypeEqual(elemType, colType):
			continue
		case elemType.Kind() == IntKind && colType.Kind() == FloatKind:
			elemType = colType
		case elemType.Kind() == FloatKind && colType.Kind() == IntKind:
			continue
		default:
			return nil, false
		}
	}
	return elemType, true
}

func (ts *TypeSolver) TypeStructLiteral(sl *ast.StructLiteral) []Type {
	types := []Type{Unresolved{}}
	info := &ExprInfo{OutTypes: types, ExprLen: 1}
	ts.ExprCache[key(ts.FuncNameMangled, sl)] = info

	schema, ok := ts.getCanonicalStructSchema(sl.Token)
	if !ok {
		return types
	}

	row := sl.Row
	if len(row) != len(sl.Headers) {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: sl.Tok(),
			Msg:   fmt.Sprintf("struct literal row has %d values, expected %d", len(row), len(sl.Headers)),
		})
		return types
	}

	fieldIdxByHeader, err := validateStructFieldHeaders(schema, sl.Headers)
	if err != nil {
		ts.Errors = append(ts.Errors, err)
		return types
	}

	structType := *schema
	structType.Fields = append([]StructField(nil), schema.Fields...)

	for i, nameTok := range sl.Headers {
		cellType, ok := ts.typeCell(row[i], row[i].Tok())
		if !ok {
			return types
		}

		fieldIdx := fieldIdxByHeader[nameTok.Literal]
		fieldType := schema.Fields[fieldIdx].Type
		resolvedFieldType, ok := resolvedStructFieldType(fieldType, cellType)
		if !ok {
			ts.Errors = append(ts.Errors, &token.CompileError{
				Token: row[i].Tok(),
				Msg:   fmt.Sprintf("struct field %q expects %s, got %s", nameTok.Literal, fieldType.String(), cellType.String()),
			})
			return types
		}
		structType.Fields[fieldIdx].Type = resolvedFieldType
	}

	info.OutTypes = []Type{structType}
	return info.OutTypes
}

func (ts *TypeSolver) getCanonicalStructSchema(typeTok token.Token) (*Struct, bool) {
	if sc := ts.ScriptCompiler; sc != nil {
		if compiler := sc.Compiler; compiler != nil && compiler.CodeCompiler != nil {
			if schema, ok := compiler.CodeCompiler.Compiler.StructCache[typeTok.Literal]; ok {
				return schema, true
			}
		}
	}
	ts.Errors = append(ts.Errors, &token.CompileError{
		Token: typeTok,
		Msg:   fmt.Sprintf("struct type %s is not defined", typeTok.Literal),
	})
	return nil, false
}

func (ts *TypeSolver) TypeDotExpression(expr *ast.DotExpression) []Type {
	types := []Type{Unresolved{}}
	info := &ExprInfo{OutTypes: types, ExprLen: 1}
	ts.ExprCache[key(ts.FuncNameMangled, expr)] = info

	leftTypes := ts.TypeExpression(expr.Left, false)
	if len(leftTypes) != 1 {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: expr.Tok(),
			Msg:   fmt.Sprintf("field access expects a single struct value, got %d", len(leftTypes)),
		})
		return types
	}

	leftInfo := ts.ExprCache[key(ts.FuncNameMangled, expr.Left)]
	switch leftType := leftTypes[0].(type) {
	case Struct:
		for _, field := range leftType.Fields {
			if field.Name == expr.Field {
				info.OutTypes = []Type{field.Type}
				info.HasRanges = leftInfo.HasRanges
				return info.OutTypes
			}
		}
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: expr.Tok(),
			Msg:   fmt.Sprintf("unknown field %q on struct %s", expr.Field, leftType.Name),
		})
		return types
	case Table:
		for _, column := range leftType.Columns {
			if column.Name == expr.Field {
				info.OutTypes = []Type{Array{ElemType: column.ElemType, Rank: 1}}
				info.HasRanges = leftInfo.HasRanges
				return info.OutTypes
			}
		}
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: expr.Tok(),
			Msg:   fmt.Sprintf("unknown column %q on %s", expr.Field, leftType.String()),
		})
		return types
	default:
		if !ts.awaitingType(leftTypes[0]) {
			ts.Errors = append(ts.Errors, &token.CompileError{
				Token: expr.Tok(),
				Msg:   fmt.Sprintf("field access expects a struct or table value, got %s", leftTypes[0].String()),
			})
		}
		return types
	}
}

// arrayNumCols returns column count based on headers or max row width.
func (ts *TypeSolver) arrayNumCols(al *ast.ArrayLiteral) int {
	if len(al.Headers) > 0 {
		return len(al.Headers)
	}
	if len(al.Rows) > 0 {
		return len(al.Rows[0])
	}
	return 0
}

func (ts *TypeSolver) initColTypes(n int) []Type {
	out := make([]Type, n)
	for i := 0; i < n; i++ {
		out[i] = Unresolved{}
	}
	return out
}

// typeCell infers the type of a single cell expression. Returns (type, ok).
// The generic unresolved-cell diagnostic fires only when typing the cell
// reported nothing; re-reporting would cascade once per enclosing level.
func (ts *TypeSolver) typeCell(expr ast.Expression, tok token.Token) (Type, bool) {
	errorsBefore := len(ts.Errors)
	tps := ts.TypeExpression(expr, false) // cells are nested, not root
	if len(tps) != 1 {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: tok,
			Msg:   fmt.Sprintf("bracket literal cell produced %d types; expected 1", len(tps)),
		})
		return Unresolved{}, false
	}
	cellType := tps[0]
	// A cell awaiting any part of its type keeps its literal pending: merging
	// the other cells alone could settle a type this cell still changes.
	if ts.awaitingType(cellType) {
		return Unresolved{}, false
	}
	if cellType.Kind() == UnresolvedKind {
		if len(ts.Errors) == errorsBefore {
			ts.Errors = append(ts.Errors, &token.CompileError{Token: tok, Msg: "bracket literal cell type could not be resolved"})
		}
		return Unresolved{}, false
	}
	return cellType, true
}

// mergeColType merges a new cell type into the running column type, enforcing
// allowed schemas and numeric promotion (I64 -> F64). Reports errors against tok.
func (ts *TypeSolver) mergeColType(cur Type, newT Type, colIdx int, tok token.Token) Type {
	// If the cell type is unresolved, skip it.
	if newT.Kind() == UnresolvedKind {
		return cur
	}

	// Normalize strings to StrH since runtime always heap-copies into arrays.
	if newT.Kind() == StrKind {
		newT = StrH{}
	}

	// Only allow I64, F64, or Str as array elements.
	if !allowedCollectionElement(newT) {
		ts.Errors = append(ts.Errors, &token.CompileError{Token: tok, Msg: fmt.Sprintf("unsupported bracket literal element type %s in column %d", newT.String(), colIdx)})
		return cur
	}

	// If column schema not yet set, adopt the new type.
	if cur.Kind() == UnresolvedKind {
		return newT
	}

	// Exact match: stable.
	if TypeEqual(cur, newT) {
		return cur
	}

	// Numeric promotion to F64 is allowed.
	if cur.Kind() == IntKind && newT.Kind() == FloatKind {
		return newT
	}
	if cur.Kind() == FloatKind && newT.Kind() == IntKind {
		return cur
	}

	// Otherwise, incompatible column schema.
	ts.Errors = append(ts.Errors, &token.CompileError{Token: tok, Msg: fmt.Sprintf("cannot mix %s and %s in column %d", cur.String(), newT.String(), colIdx)})
	return cur
}

// allowedCollectionElement reports whether a value can be stored in the
// runtime backing arrays used by arrays and tables.
func allowedCollectionElement(t Type) bool {
	switch v := t.(type) {
	case Int:
		return v.Width == 64
	case Float:
		return v.Width == 64
	case StrG, StrH:
		return true
	default:
		return false
	}
}

func (ts *TypeSolver) boundDependsOnRange(expr ast.Expression) bool {
	info := ts.ExprCache[key(ts.FuncNameMangled, expr)]
	return info.HasRanges
}

func (ts *TypeSolver) rejectRangeDependentBound(boundName string, expr ast.Expression, tok token.Token) {
	if !ts.boundDependsOnRange(expr) {
		return
	}
	ts.Errors = append(ts.Errors, &token.CompileError{
		Token: tok,
		Msg:   fmt.Sprintf("range %s cannot depend on range values in this scope; use a scalar iterator context (for example, inside a function/body loop)", boundName),
	})
}

// rejectZeroStep reports a range literal whose step constantInt proves 0, such
// as 0, -0, (1 - 1) or (n - n): the range would never advance. Any other zero
// step yields no element.
func (ts *TypeSolver) rejectZeroStep(step ast.Expression) {
	if value, ok := constantInt(step); !ok || value != 0 {
		return
	}

	ts.Errors = append(ts.Errors, &token.CompileError{
		Token: step.Tok(),
		Msg:   "range step is 0, so the range would never advance; use a nonzero step",
	})
}

func (ts *TypeSolver) TypeRangeExpression(r *ast.RangeLiteral, isRoot bool) []Type {
	// infer start and stop - these are nested expressions
	startT := ts.TypeExpression(r.Start, false)
	stopT := ts.TypeExpression(r.Stop, false)
	if len(startT) != 1 || len(stopT) != 1 {
		ce := &token.CompileError{
			Token: r.Tok(),
			Msg:   fmt.Sprintf("start and stop in range should be of length 1. start length: %d, stop length: %d", len(startT), len(stopT)),
		}
		ts.Errors = append(ts.Errors, ce)
	}
	ts.rejectRangeDependentBound("start", r.Start, r.Tok())
	ts.rejectRangeDependentBound("stop", r.Stop, r.Tok())
	bounds := []Type{startT[0], stopT[0]}
	// optional step
	if r.Step != nil {
		stepT := ts.TypeExpression(r.Step, false)
		if len(stepT) != 1 {
			ce := &token.CompileError{
				Token: r.Tok(),
				Msg:   fmt.Sprintf("range step got from expression should have length 1. step length: %d", len(stepT)),
			}
			ts.Errors = append(ts.Errors, ce)
		}
		ts.rejectRangeDependentBound("step", r.Step, r.Tok())
		ts.rejectZeroStep(r.Step)
		bounds = append(bounds, stepT[0])
	}
	// A bound still awaiting its type postpones these checks to a later pass.
	if !slices.ContainsFunc(bounds, ts.awaitingType) {
		ts.checkRangeBoundTypes(r.Tok(), bounds)
	}
	if !isRoot {
		types := []Type{Int{Width: 64}}
		ts.ExprCache[key(ts.FuncNameMangled, r)] = &ExprInfo{OutTypes: types, ExprLen: 1, HasRanges: true}
		return types // nested: return inner type
	}
	// root: return Range type
	types := []Type{Range{Iter: startT[0]}}
	ts.ExprCache[key(ts.FuncNameMangled, r)] = &ExprInfo{OutTypes: types, ExprLen: 1, HasRanges: true}
	return types
}

// rangeBoundNames names a range literal's bounds in source order.
var rangeBoundNames = [...]string{"start", "stop", "step"}

// checkRangeBoundTypes requires integer bounds that all have the start's type.
// It reports the first rule broken, once, with every bound's type.
func (ts *TypeSolver) checkRangeBoundTypes(tok token.Token, bounds []Type) {
	start := bounds[0]
	allInt, sameType := start.Kind() == IntKind, true
	for _, bound := range bounds[1:] {
		allInt = allInt && bound.Kind() == IntKind
		sameType = sameType && TypeEqual(bound, start)
	}
	var rule string
	switch {
	case !allInt:
		rule = "range bounds should be Integer"
	case !sameType:
		rule = "range bounds must have the same type"
	default:
		return
	}
	boundTypes := make([]string, len(bounds))
	for i, bound := range bounds {
		boundTypes[i] = fmt.Sprintf("%s type: %s", rangeBoundNames[i], bound)
	}
	ts.Errors = append(ts.Errors, &token.CompileError{
		Token: tok,
		Msg:   rule + ". " + strings.Join(boundTypes, ", "),
	})
}

func (ts *TypeSolver) TypeArrayRangeExpression(ax *ast.ArrayRangeExpression, _ bool) []Type {
	info := &ExprInfo{OutTypes: []Type{Unresolved{}}, ExprLen: 1}
	ts.ExprCache[key(ts.FuncNameMangled, ax)] = info

	arrType, ok := ts.expectSingleArray(ax.Array, ax.Tok(), "array access")
	// The index is typed before any return, because range handling and the
	// ||, && and condition checks visit every child. Preserve its Range type
	// long enough to validate the driver; the enclosing range rewrite later
	// shadows it with a scalar index.
	idxTypes := ts.TypeExpression(ax.Range, true)
	if !ok || ts.awaitingType(arrType) {
		return info.OutTypes
	}
	resultType := arrayIndexResultType(arrType)
	info.HasRanges = ts.ExprCache[key(ts.FuncNameMangled, ax.Array)].HasRanges || ts.ExprCache[key(ts.FuncNameMangled, ax.Range)].HasRanges
	if len(idxTypes) != 1 {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: ax.Tok(),
			Msg:   fmt.Sprintf("array index expects a single value, got %d", len(idxTypes)),
		})
		return info.OutTypes
	}

	// The result type does not depend on the index's, so an index still
	// awaiting its type only postpones the checks below.
	idxType := idxTypes[0]
	if ts.awaitingType(idxType) {
		info.OutTypes = []Type{resultType}
		return info.OutTypes
	}
	if idxType.Kind() != IntKind && idxType.Kind() != RangeKind {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: ax.Tok(),
			Msg:   fmt.Sprintf("array index expects an integer or range, got %s", idxType),
		})
		return info.OutTypes
	}
	if idxType.Kind() == IntKind {
		idxInt := idxType.(Int)
		// I1 behaves like a predicate; using it as an array index hides bugs.
		// Wider integer kinds are normalized to runtime index width during codegen.
		if idxInt.Width == 1 {
			ts.Errors = append(ts.Errors, &token.CompileError{
				Token: ax.Tok(),
				Msg:   "array index cannot be I1; use an integer index",
			})
			return info.OutTypes
		}
	}
	if idxType.Kind() == RangeKind {
		iterType := idxType.(Range).Iter
		if !TypeEqual(iterType, I64) {
			ts.Errors = append(ts.Errors, &token.CompileError{
				Token: ax.Tok(),
				Msg:   fmt.Sprintf("range-valued array index expects an I64 iterator, got %s", iterType),
			})
			return info.OutTypes
		}
	}

	// A ranged index is an ephemeral stream of resultType values, not a
	// first-class view. Its surrounding context retains the final value,
	// collects all values, or invokes a function once per yielded element.
	info.OutTypes = []Type{resultType}
	info.ExprLen = 1
	return info.OutTypes
}

func (ts *TypeSolver) TypeExpression(expr ast.Expression, isRoot bool) (types []Type) {
	oldErrs := len(ts.Errors)
	types = []Type{}
	switch e := expr.(type) {
	case *ast.IntegerLiteral:
		types = append(types, Int{Width: 64})
		ts.ExprCache[key(ts.FuncNameMangled, e)] = &ExprInfo{OutTypes: types, ExprLen: 1}
	case *ast.FloatLiteral:
		types = append(types, Float{Width: 64})
		ts.ExprCache[key(ts.FuncNameMangled, e)] = &ExprInfo{OutTypes: types, ExprLen: 1}
	case *ast.StringLiteral:
		// Check if string has valid format markers - if so, it's a heap string
		var strType Type = StrG{}
		if hasValidMarkers(e.Token.Literal, ts.isDefined) {
			strType = StrH{}
		}
		types = append(types, strType)
		ts.ExprCache[key(ts.FuncNameMangled, e)] = &ExprInfo{OutTypes: types, ExprLen: 1}
	case *ast.ArrayLiteral:
		types = append(types, ts.TypeArrayExpression(e)...)
	case *ast.StructLiteral:
		types = append(types, ts.TypeStructLiteral(e)...)
	case *ast.ArrayRangeExpression:
		types = append(types, ts.TypeArrayRangeExpression(e, isRoot)...)
	case *ast.DotExpression:
		types = append(types, ts.TypeDotExpression(e)...)
	case *ast.RangeLiteral:
		types = append(types, ts.TypeRangeExpression(e, isRoot)...)
	case *ast.Identifier:
		t := ts.TypeIdentifier(e)
		// At root level, keep Range type; nested, extract inner type
		if !isRoot && t.Kind() == RangeKind {
			types = append(types, t.(Range).Iter)
			return
		}
		types = append(types, t)
	case *ast.InfixExpression:
		types = ts.TypeInfixExpression(e)
	case *ast.PrefixExpression:
		types = ts.TypePrefixExpression(e)
	case *ast.CallExpression:
		types = ts.TypeCallExpression(e, isRoot)
	default:
		panic(fmt.Sprintf("unsupported expression type %T to infer type", e))
	}

	if len(ts.Errors) > oldErrs {
		return
	}

	if isRoot {
		ts.HandleRanges(expr)
	}
	return
}

func (ts *TypeSolver) GetIdentifier(name string) (Type, bool) {
	if t, ok := Get(ts.Scopes, name); ok {
		if ptr, yes := t.(Ptr); yes {
			return ptr.Elem, true
		}
		return t, true
	}

	// get any constants from the code compiler
	compiler := ts.ScriptCompiler.Compiler
	cc := compiler.CodeCompiler.Compiler
	if s, ok := Get(cc.Scopes, name); ok {
		t := s.Type
		if ptr, yes := t.(Ptr); yes {
			return ptr.Elem, true
		}
		return t, true
	}

	return Unresolved{}, false
}

func (ts *TypeSolver) isDefined(name string) bool {
	_, ok := ts.GetIdentifier(name)
	return ok
}

// Type Identifier returns type of identifier if it is not a pointer
// If it is a pointer then returns type of the element it points to
// This is because we automatically dereference if it's a pointer
func (ts *TypeSolver) TypeIdentifier(ident *ast.Identifier) (t Type) {
	var ok bool
	t, ok = ts.GetIdentifier(ident.Value)
	if !ok {
		cerr := &token.CompileError{
			Token: ident.Token,
			Msg:   fmt.Sprintf("undefined identifier: %s", ident.Value),
		}
		ts.Errors = append(ts.Errors, cerr)
		t = Unresolved{}
		ts.ExprCache[key(ts.FuncNameMangled, ident)] = &ExprInfo{OutTypes: []Type{t}, ExprLen: 1}
		return
	}

	ts.ExprCache[key(ts.FuncNameMangled, ident)] = &ExprInfo{OutTypes: []Type{t}, ExprLen: 1, HasRanges: t.Kind() == RangeKind}
	return
}

// typeInfixArrayMask validates that element-wise comparison is supported
// for an array mask (comparison in value position with at least one array operand).
func (ts *TypeSolver) typeInfixArrayMask(leftType, rightType Type, op string, tok token.Token) {
	cmpLeft := leftType
	cmpRight := rightType
	if leftType.Kind() == ArrayKind {
		cmpLeft = leftType.(Array).ElemType
	}
	if rightType.Kind() == ArrayKind {
		cmpRight = rightType.(Array).ElemType
	}
	ts.TypeInfixOp(cmpLeft, cmpRight, op, tok)
}

// typeInfixSlot types a single slot of an infix expression, returning the
// result type and the cond-expr lowering mode for that slot.
func (ts *TypeSolver) typeInfixSlot(expr *ast.InfixExpression, leftType, rightType Type, isValueCmp bool) (Type, CondMode) {
	if ptr, ok := leftType.(Ptr); ok {
		leftType = ptr.Elem
	}
	if ptr, ok := rightType.(Ptr); ok {
		rightType = ptr.Elem
	}

	if ts.pendingOperand(leftType) || ts.pendingOperand(rightType) {
		return Unresolved{}, CondNone
	}

	// Array mask: comparison in value position with an array operand. Each cell
	// yields its LHS where the comparison holds, else 0 (length-preserving). For
	// scalar-array, this produces an array of the scalar LHS type that broadcasts
	// the scalar across the array's length.
	if isValueCmp && (leftType.Kind() == ArrayKind || rightType.Kind() == ArrayKind) {
		ts.typeInfixArrayMask(leftType, rightType, expr.Operator, expr.Token)
		if leftType.Kind() == ArrayKind {
			return leftType, CondArray
		}
		// Normalize strings to StrH since the mask copies the ones it keeps.
		if leftType.Kind() == StrKind {
			leftType = StrH{}
		}
		return Array{ElemType: leftType, Rank: rightType.(Array).Rank}, CondArray
	}

	if leftType.Kind() == ArrayKind || rightType.Kind() == ArrayKind {
		return ts.TypeArrayInfix(leftType, rightType, expr.Operator, expr.Token), CondNone
	}

	resultType := ts.TypeInfixOp(leftType, rightType, expr.Operator, expr.Token)

	// Conditional expression: comparison in value position returns LHS type
	if isValueCmp {
		return leftType, CondScalar
	}

	return resultType, CondNone
}

func (ts *TypeSolver) logicalOrValueType(leftType, rightType Type, tok token.Token) Type {
	if ptr, ok := leftType.(Ptr); ok {
		leftType = ptr.Elem
	}
	if ptr, ok := rightType.(Ptr); ok {
		rightType = ptr.Elem
	}

	switch {
	case ts.pendingOperand(leftType):
		return rightType
	case ts.pendingOperand(rightType):
		return leftType
	case leftType.Kind() == StrKind && rightType.Kind() == StrKind:
		return mergeStringFlavor(leftType, rightType)
	case TypeEqual(leftType, rightType):
		return leftType
	default:
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: tok,
			Msg:   fmt.Sprintf("logical OR value operands must have matching output types, got %s and %s", leftType, rightType),
		})
		return Unresolved{}
	}
}

// typesResolved reports whether a slice is non-empty and every type in it is
// resolved. Used to defer condition diagnostics until operand types settle
// during fixpoint iteration (an unresolved cell may still become a comparison).
func typesResolved(types []Type) bool {
	if len(types) == 0 {
		return false
	}
	for _, t := range types {
		if t.Kind() == UnresolvedKind {
			return false
		}
	}
	return true
}

// anyArrayCell reports whether any cell of a value-position condition is an array.
// A gate is the cell-wise conjunction of scalar comparisons; an array comparison
// is a mask (it yields an array value, not a boolean), so gate lowering only ANDs
// the scalar cells and silently drops an array cell. A gate condition must therefore
// have no array cell — checked across every cell, not just the first, so a mixed
// scalar/array multi-return comparison (Pair > Pair where one slot is an array)
// is rejected.
func anyArrayCell(condTypes []Type) bool {
	for _, t := range condTypes {
		if t.Kind() == ArrayKind {
			return true
		}
	}
	return false
}

func (ts *TypeSolver) typeLogicalOrExpression(expr *ast.InfixExpression, left, right []Type) []Type {
	leftInfo := ts.ExprCache[key(ts.FuncNameMangled, expr.Left)]
	rightInfo := ts.ExprCache[key(ts.FuncNameMangled, expr.Right)]

	// Value-position || is left-biased fallback (yield left, else right), so the
	// left must be able to fail or the fallback is dead. Failure may come from
	// its root or a propagating child, e.g. ((i > 2 < 8) ^ 2) || -1. Naming the
	// left operand shows when arithmetic took the rest: in b > 2 && 10 + 2 || 7
	// it is 2.
	if !ts.expressionCanFail(expr.Left) {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: expr.Token,
			Msg:   fmt.Sprintf("logical OR in value position requires a conditional left operand, but its left operand is %s (|| binds tighter than arithmetic)", expr.Left),
		})
	}

	// Only a value needs its sides' types to agree. A mask is a value, not a
	// condition, so a side only tested must not be an array.
	if ts.tested[expr] {
		if typesResolved(left) && anyArrayCell(left) || typesResolved(right) && anyArrayCell(right) {
			ts.Errors = append(ts.Errors, &token.CompileError{
				Token: expr.Token,
				Msg:   "logical OR condition must produce scalar values, not an array",
			})
		}
		return ts.typeTestedLogical(expr, max(len(left), len(right)), CondOr)
	}

	vars := ts.ScriptCompiler.Compiler.FuncCache[ts.FuncNameMangled].Vars
	left = yieldedStorage(ts.ExprCache, ts.FuncNameMangled, vars, expr.Left, left)
	right = yieldedStorage(ts.ExprCache, ts.FuncNameMangled, vars, expr.Right, right)
	n := max(len(left), len(right))
	types := make([]Type, n)
	compareModes := make([]CondMode, n)
	for i := range n {
		types[i] = ts.logicalOrValueType(slotAt(left, i), slotAt(right, i), expr.Token)
		compareModes[i] = CondOr
	}

	ts.ExprCache[key(ts.FuncNameMangled, expr)] = &ExprInfo{
		OutTypes:     types,
		ExprLen:      len(types),
		HasRanges:    leftInfo.HasRanges || rightInfo.HasRanges,
		CompareModes: compareModes,
	}
	return types
}

// unrangedRead reports an index read that reads no range, not even one a
// format width names. A ranged read alone gives legacy lowering no condition
// to fold, so it waits for the ranged fallback (matrix row 7e, planned for
// Step 7).
func (ts *TypeSolver) unrangedRead(expr ast.Expression) bool {
	_, isRead := expr.(*ast.ArrayRangeExpression)
	return isRead && !ts.readsRange(expr)
}

// typeLogicalAndExpression types a value-position && as a gating AND: slot i
// yields the right side's slot i only when the left's slot i yields, so the
// result types are the right side's. The left never materializes into the
// result, so its slot types need not match the right's — it only has to be
// able to fail, or the gate is dead. Its slots pair with the right's like any
// operator's, a single slot on either side repeating.
func (ts *TypeSolver) typeLogicalAndExpression(expr *ast.InfixExpression, left, right []Type) []Type {
	leftInfo := ts.ExprCache[key(ts.FuncNameMangled, expr.Left)]
	rightInfo := ts.ExprCache[key(ts.FuncNameMangled, expr.Right)]

	// An array lane is a mask — a value, not a boolean — so it cannot gate:
	// folding or zipping would silently ignore it (the same rule anyArrayCell
	// enforces for statement gates). The right side gates where the && is only
	// tested.
	if typesResolved(left) && anyArrayCell(left) || ts.tested[expr] && typesResolved(right) && anyArrayCell(right) {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: expr.Token,
			Msg:   "logical AND condition must produce scalar values, not an array",
		})
	}

	// An && chain is conditions followed by one value, however it is grouped,
	// so each && checks the operand just before it, the last of its left
	// side's chain. That operand gates only if it can fail — an always-yielding
	// || never gates — and failure may come from a propagating child in
	// arithmetic, e.g. ((i > 2 < 8) ^ 2) && v.
	if !ts.expressionCanFail(ast.LastAndOperand(expr.Left)) {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: expr.Token,
			Msg:   "logical AND in value position requires a conditional left operand",
		})
	}

	if ts.tested[expr] {
		return ts.typeTestedLogical(expr, max(len(left), len(right)), CondAnd)
	}

	vars := ts.ScriptCompiler.Compiler.FuncCache[ts.FuncNameMangled].Vars
	right = yieldedStorage(ts.ExprCache, ts.FuncNameMangled, vars, expr.Right, right)
	n := max(len(left), len(right))
	types := make([]Type, n)
	compareModes := make([]CondMode, n)
	for i := range n {
		t := slotAt(right, i)
		if ptr, ok := t.(Ptr); ok {
			t = ptr.Elem
		}
		types[i] = t
		compareModes[i] = CondAnd
	}

	ts.ExprCache[key(ts.FuncNameMangled, expr)] = &ExprInfo{
		OutTypes:     types,
		ExprLen:      len(types),
		HasRanges:    leftInfo.HasRanges || rightInfo.HasRanges,
		CompareModes: compareModes,
	}
	return types
}

// typeTestedLogical types expr, an || or an && of mode with n slots whose
// value nothing reads, only whether it yields: no slot has a value, whatever
// its sides' types.
func (ts *TypeSolver) typeTestedLogical(expr *ast.InfixExpression, n int, mode CondMode) []Type {
	types := slices.Repeat([]Type{NoValue{}}, n)
	compareModes := slices.Repeat([]CondMode{mode}, n)
	ts.ExprCache[key(ts.FuncNameMangled, expr)] = &ExprInfo{
		OutTypes:     types,
		ExprLen:      len(types),
		HasRanges:    ts.ExprCache[key(ts.FuncNameMangled, expr.Left)].HasRanges || ts.ExprCache[key(ts.FuncNameMangled, expr.Right)].HasRanges,
		CompareModes: compareModes,
	}
	return types
}

// finalAnd returns the && of and's chain whose right side is the chain's last
// operand.
func finalAnd(and *ast.InfixExpression) *ast.InfixExpression {
	if right, ok := ast.IsLogicalAnd(and.Right); ok {
		return finalAnd(right)
	}
	return and
}

// typeRootExpression types one root of a statement, a condition, a value or a
// print's arguments, and where that reported no error, so that every node in
// it is typed, rejects each && in it whose value is never used and whose last
// operand can never fail. tested says the root's own value is never used, as a
// condition's is.
func (ts *TypeSolver) typeRootExpression(expr ast.Expression, tested bool) []Type {
	if tested {
		ts.tested[expr] = true
	}
	errs := len(ts.Errors)
	types := ts.TypeExpression(expr, true)
	if len(ts.Errors) == errs {
		ts.validateTestedAnds(expr)
	}
	return types
}

// validateTestedAnds holds the last operand of an && whose value is never
// used, only whether it yields, to being able to fail: a condition, or a read,
// which fails where its index is out of bounds. One that always yields decides
// nothing, as 5 does in (a > 2 && 5 || b > 5) && 7, unless it reads a range,
// as a range driver does in a gate.
func (ts *TypeSolver) validateTestedAnds(expr ast.Expression) {
	and, ok := ast.IsLogicalAnd(expr)
	if !ok {
		for _, child := range ast.ExprChildren(expr) {
			ts.validateTestedAnds(child)
		}
		return
	}

	sides := ast.LogicalSides(expr, token.SYM_COND_AND)
	for _, side := range sides[:len(sides)-1] {
		ts.validateTestedAnds(side)
	}

	final := finalAnd(and)
	if ts.tested[and] && !ts.readsRange(final.Right) && !ts.expressionCanFail(final.Right) {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: final.Token,
			Msg:   fmt.Sprintf("logical AND whose value is never used requires a conditional last operand, but its last operand is %s", final.Right),
		})
	}
	ts.validateTestedAnds(final.Right)
}

// readsRange reports whether expr reads a range outside every array literal
// in it, the only range that can drive it: a collector consumes its own, and
// range discovery does not enter a block literal's cells. HasRanges marks such
// a read, but marks one a format width names only where HandleRanges walks:
// not in a block literal's cell, where expr itself can sit.
func (ts *TypeSolver) readsRange(expr ast.Expression) bool {
	if ts.ExprCache[key(ts.FuncNameMangled, expr)].HasRanges {
		return true
	}

	switch e := expr.(type) {
	case *ast.ArrayLiteral:
		return false
	case *ast.StringLiteral:
		return len(ts.formatRanges(e)) > 0
	}
	return slices.ContainsFunc(ast.ExprChildren(expr), ts.readsRange)
}

// countInvalid reports whether expr's count is invalid.
func (ts *TypeSolver) countInvalid(expr ast.Expression) bool {
	return ts.ExprCache[key(ts.FuncNameMangled, expr)].InvalidCount
}

// invalidCount records that expr's count is unknown after a reported error,
// its own or an operand's, so the checks that count its values skip it.
func (ts *TypeSolver) invalidCount(expr ast.Expression) []Type {
	types := []Type{Unresolved{}}
	ts.ExprCache[key(ts.FuncNameMangled, expr)] = &ExprInfo{OutTypes: types, ExprLen: 1, InvalidCount: true}
	return types
}

// TypeInfixExpression returns output types of infix expression
// If either left or right operands are pointers, it will dereference them
// This is because pointers are automatically dereferenced
func (ts *TypeSolver) TypeInfixExpression(expr *ast.InfixExpression) (types []Type) {
	// An && tests its left side, and an || or an && only tested tests both.
	if expr.IsLogicalAnd() {
		ts.tested[expr.Left] = true
	}
	if (expr.IsLogicalAnd() || expr.IsLogicalOr()) && ts.tested[expr] {
		ts.tested[expr.Left] = true
		ts.tested[expr.Right] = true
	}

	left := ts.TypeExpression(expr.Left, false)
	right := ts.TypeExpression(expr.Right, false)
	if ts.countInvalid(expr.Left) || ts.countInvalid(expr.Right) {
		return ts.invalidCount(expr)
	}

	if !operandsLineUp(len(left), len(right)) {
		ce := &token.CompileError{
			Token: expr.Token,
			Msg:   operandMismatch(expr.Token.Literal, len(left), len(right)),
		}
		ts.Errors = append(ts.Errors, ce)
		return ts.invalidCount(expr)
	}

	if expr.IsLogicalAnd() {
		return ts.typeLogicalAndExpression(expr, left, right)
	}

	if expr.IsLogicalOr() {
		return ts.typeLogicalOrExpression(expr, left, right)
	}

	isValueCmp := ts.InValueExpr && expr.Token.IsComparison()
	n := max(len(left), len(right))
	types = make([]Type, n)
	compareModes := make([]CondMode, n)
	for i := range n {
		types[i], compareModes[i] = ts.typeInfixSlot(expr, slotAt(left, i), slotAt(right, i), isValueCmp)
	}

	// Create new entry
	ts.ExprCache[key(ts.FuncNameMangled, expr)] = &ExprInfo{
		OutTypes:     types,
		ExprLen:      len(types),
		HasRanges:    ts.ExprCache[key(ts.FuncNameMangled, expr.Left)].HasRanges || ts.ExprCache[key(ts.FuncNameMangled, expr.Right)].HasRanges,
		CompareModes: compareModes,
	}

	return
}

// treeHasLogicalCond reports whether expr's tree contains a bare value-position
// || or &&. An array literal resolves one in a cell locally, so it stays a
// boundary. The compiler routes ranged ||/&& trees to per-iteration staging
// with it (solver and compiler share the same ExprCache map).
func treeHasLogicalCond(cache map[ExprKey]*ExprInfo, funcNameMangled string, expr ast.Expression) bool {
	if infix, ok := expr.(*ast.InfixExpression); ok && (infix.IsLogicalOr() || infix.IsLogicalAnd()) {
		info := cache[key(funcNameMangled, expr)]
		if info.HasFallbackOr() || info.HasCondAnd() {
			return true
		}
	}
	if _, ok := expr.(*ast.ArrayLiteral); ok {
		return false
	}
	for _, child := range ast.ExprChildren(expr) {
		if treeHasLogicalCond(cache, funcNameMangled, child) {
			return true
		}
	}
	return false
}

func (ts *TypeSolver) TypeArrayInfix(left, right Type, op string, tok token.Token) Type {
	// Handle string concatenation early - always returns heap-allocated string
	if op == token.SYM_CONCAT && left.Kind() == StrKind && right.Kind() == StrKind {
		return StrH{}
	}

	leftIsArr := left.Kind() == ArrayKind
	rightIsArr := right.Kind() == ArrayKind

	// Route to specialized handlers based on operand types
	if leftIsArr && rightIsArr {
		return ts.typeArrayArrayInfix(left.(Array), right.(Array), op, tok)
	}

	if leftIsArr || rightIsArr {
		return ts.typeArrayScalarInfix(left, right, leftIsArr, op, tok)
	}

	// Both are scalars - use standard scalar type inference
	return ts.TypeInfixOp(left, right, op, tok)
}

// typeArrayArrayInfix handles operations where both operands are arrays
func (ts *TypeSolver) typeArrayArrayInfix(leftArr, rightArr Array, op string, tok token.Token) Type {
	if op == token.SYM_CONCAT {
		return ts.concatArrayTypes(leftArr, rightArr, tok)
	}
	if leftArr.Rank != rightArr.Rank {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: tok,
			Msg:   fmt.Sprintf("operator %q requires arrays with the same rank, got %d and %d", op, leftArr.Rank, rightArr.Rank),
		})
		return Unresolved{}
	}

	// Element-wise operations - resolve element types
	leftElem := leftArr.ElemType
	rightElem := rightArr.ElemType

	resultElem := ts.resolveArrayElemTypes(leftElem, rightElem, op, tok)

	// Return array type with dynamic length (determined at runtime)
	return Array{ElemType: resultElem, Rank: leftArr.Rank}
}

// resolveArrayElemTypes handles unresolved element types and type inference for array operations.
func (ts *TypeSolver) resolveArrayElemTypes(leftElem, rightElem Type, op string, tok token.Token) Type {
	leftUnresolved := leftElem.Kind() == UnresolvedKind
	rightUnresolved := rightElem.Kind() == UnresolvedKind

	// Element-wise operations need an element type.
	if leftUnresolved && rightUnresolved {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: tok,
			Msg:   fmt.Sprintf("operator %q on unresolved arrays requires an element type", op),
		})
		return Unresolved{}
	}

	// One side unresolved - use the resolved type
	if leftUnresolved {
		return rightElem
	}
	if rightUnresolved {
		return leftElem
	}

	// Both resolved - perform element-wise type inference
	return ts.TypeInfixOp(leftElem, rightElem, op, tok)
}

// typeArrayScalarInfix handles operations where one operand is an array and the other is a scalar
func (ts *TypeSolver) typeArrayScalarInfix(left, right Type, leftIsArr bool, op string, tok token.Token) Type {
	// Concatenation only works on arrays (and strings)
	if op == token.SYM_CONCAT {
		cerr := &token.CompileError{
			Token: tok,
			Msg:   fmt.Sprintf("concatenation requires array operands (wrap scalars in [...]), got: %s ⊕ %s", left, right),
		}
		ts.Errors = append(ts.Errors, cerr)
		return Unresolved{}
	}

	// Extract element types for type inference
	var arrType Array
	var leftType, rightType Type

	if leftIsArr {
		arrType = left.(Array)
		leftType = arrType.ElemType
		rightType = right
	} else {
		arrType = right.(Array)
		leftType = left
		rightType = arrType.ElemType
	}

	// Compute result element type
	elemType := ts.TypeInfixOp(leftType, rightType, op, tok)

	// Return array with computed element type
	return Array{ElemType: elemType, Rank: arrType.Rank}
}

func (ts *TypeSolver) TypeInfixOp(left, right Type, op string, tok token.Token) Type {
	key := opKey{
		Operator:  op,
		LeftType:  opType(left.Key()),
		RightType: opType(right.Key()),
	}

	var fn opFunc
	var ok bool
	if fn, ok = defaultOps[key]; !ok {
		cerr := &token.CompileError{
			Token: tok,
			Msg:   fmt.Sprintf("unsupported operator: %+v for types: %s, %s", tok, left, right),
		}
		ts.Errors = append(ts.Errors, cerr)
		return Unresolved{}
	}

	leftSym := &Symbol{
		Val:  llvm.Value{},
		Type: left,
	}
	rightSym := &Symbol{
		Val:  llvm.Value{},
		Type: right,
	}
	// compiler shouldn't matter as we are only inferring types
	// need to give compile flag as false to fn
	return fn(ts.ScriptCompiler.Compiler, leftSym, rightSym, false).Type
}

// TypePrefixExpression returns type of prefix expression output if input is not a pointer
// If input is a pointer then it applies prefix expression to the element pointed to
// This is because we automatically dereference if it's a pointer
func (ts *TypeSolver) TypePrefixExpression(expr *ast.PrefixExpression) (types []Type) {
	// Operand is nested, so ranges become their inner type
	operand := ts.TypeExpression(expr.Right, false)
	if ts.countInvalid(expr.Right) {
		return ts.invalidCount(expr)
	}

	types = []Type{}
	for _, opType := range operand {
		if ptr, yes := opType.(Ptr); yes {
			opType = ptr.Elem
		}

		if ts.pendingOperand(opType) {
			types = append(types, Unresolved{})
			continue
		}

		isArrayExpr := false
		origArrayType := Array{}
		if opType.Kind() == ArrayKind {
			isArrayExpr = true
			origArrayType = opType.(Array)
			opType = origArrayType.ElemType
		}

		opKey := unaryOpKey{
			Operator:    expr.Operator,
			OperandType: opType,
		}

		var fn unaryOpFunc
		var ok bool
		if fn, ok = defaultUnaryOps[opKey]; !ok {
			cerr := &token.CompileError{
				Token: expr.Token,
				Msg:   fmt.Sprintf("unsupported unary operator: %q for type: %s", expr.Operator, opType),
			}
			ts.Errors = append(ts.Errors, cerr)
			types = append(types, Unresolved{})
			continue
		}

		opSym := &Symbol{
			Val:  llvm.Value{},
			Type: opType,
		}
		// compiler shouldn't matter as we are only inferring types
		// need to give compile flag as false to function
		resultType := fn(ts.ScriptCompiler.Compiler, opSym, false).Type

		if isArrayExpr {
			finalType := Array{ElemType: resultType, Rank: origArrayType.Rank}
			types = append(types, finalType)
			continue
		}

		types = append(types, resultType)
	}

	// Create new entry
	ts.ExprCache[key(ts.FuncNameMangled, expr)] = &ExprInfo{
		OutTypes:  types,
		ExprLen:   len(types),
		HasRanges: ts.ExprCache[key(ts.FuncNameMangled, expr.Right)].HasRanges,
	}

	return
}

// inside a call expression a Range becomes its interior type
func (ts *TypeSolver) TypeCallExpression(ce *ast.CallExpression, isRoot bool) []Type {
	info := &ExprInfo{OutTypes: []Type{Unresolved{}}, ExprLen: 1}
	ts.ExprCache[key(ts.FuncNameMangled, ce)] = info

	args, innerArgs, loopInside := ts.collectCallArgs(ce, isRoot)

	// Compute hasRanges from all arguments
	hasRanges := false
	for _, e := range ce.Arguments {
		if ts.ExprCache[key(ts.FuncNameMangled, e)].HasRanges {
			hasRanges = true
			break
		}
	}
	// Print has no callee body that can own iteration. Any driver arguments are
	// expanded at the statement and printed as yielded scalar values.
	if ce.Function.Value == Print {
		loopInside = false
		args = innerArgs
	}
	info.CallParamTypes = append([]Type(nil), args...)
	info.ScalarCallParamTypes = append([]Type(nil), innerArgs...)

	// Handle builtins - no template lookup needed
	if builtin, ok := Builtins[ce.Function.Value]; ok {
		info.OutTypes = append([]Type(nil), builtin.ReturnTypes...)
		info.ExprLen = len(info.OutTypes)
		info.HasRanges = hasRanges
		info.LoopInside = loopInside
		return info.OutTypes
	}

	// A template is found by the number of values its arguments yield, which
	// an argument with an invalid count leaves unknown.
	if slices.ContainsFunc(ce.Arguments, ts.countInvalid) {
		info.InvalidCount = true
		return info.OutTypes
	}

	template, mangled, ok := ts.lookupCallTemplate(ce, args)
	if !ok {
		info.InvalidCount = true
		return info.OutTypes
	}

	f := ts.InferFuncTypes(ce, innerArgs, mangled, template)
	info.OutTypes = append([]Type(nil), f.Sig.OutTypes...)
	info.ExprLen = len(info.OutTypes)
	info.HasRanges = hasRanges
	info.LoopInside = loopInside
	return info.OutTypes
}

// TypeExprsForIter types a call's arguments and determines whether iteration
// should happen externally (loopInside=false) or be handled by callees (loopInside=true).
// When loopInside=false, ensures scalar variants exist for any calls that expected
// to handle ranges internally. Returns the outer types for each argument and the
// bindings the call writes.
func (ts *TypeSolver) TypeExprsForIter(ce *ast.CallExpression, isRoot bool) (outerTypes [][]Type, dests []string, loopInside bool) {
	exprs := ce.Arguments
	outerTypes = make([][]Type, len(exprs))
	for i, e := range exprs {
		outerTypes[i] = ts.TypeExpression(e, isRoot)
	}
	// The callee's outputs bound the destinations, and the callee is found by
	// how many values the arguments yield, so every argument is typed first.
	dests = ts.callDestinations(ce, outerTypes)

	loopInside = true
	for _, e := range exprs {
		// A root call's arguments are typed as roots, so range discovery has
		// already recorded the drivers typing misses, a format width's among them.
		if ts.ExprCache[key(ts.FuncNameMangled, e)].HasRangeDrivers() && !ts.isBareRangeExpr(e, dests) {
			loopInside = false
		}
	}

	// Reusing one driver in multiple parameters means those parameters advance
	// together, not as a cartesian product. A callee specialization has one loop
	// per Range/ArrayRange parameter, so keep this case at the caller where the
	// shared RangeInfo is naturally deduplicated.
	if loopInside && callArgsShareRangeDriver(exprs, ts.ExprCache, ts.FuncNameMangled) {
		loopInside = false
	}

	if loopInside {
		return
	}

	// loopInside=false: iteration happens externally via withLoopNest.
	// Inside that loop, ranges become scalars. But calls like Square(m) where
	// m is bare were typed with loopInside=true (Range variant only).
	// Ensure scalar variants exist for compile-time lookup.
	for _, e := range exprs {
		call, ok := e.(*ast.CallExpression)
		if !ok {
			continue
		}
		info := ts.ExprCache[key(ts.FuncNameMangled, e)]
		if !info.LoopInside {
			continue
		}
		ts.ensureScalarCallVariant(call, info)
	}
	return
}

func callArgsShareRangeDriver(exprs []ast.Expression, cache map[ExprKey]*ExprInfo, funcNameMangled string) bool {
	owner := make(map[string]int)
	for argIndex, expr := range exprs {
		info := cache[key(funcNameMangled, expr)]
		for _, driver := range info.Ranges {
			if previousArg, exists := owner[driver.Name]; exists && previousArg != argIndex {
				return true
			}
			owner[driver.Name] = argIndex
		}
	}
	return false
}

// callDestinations names the bindings a statement's value call writes: the
// statement's names from the call's first slot on, one per callee output, as
// lowering binds them (bindRangedTempOutputs). Any other call writes none.
func (ts *TypeSolver) callDestinations(ce *ast.CallExpression, argTypes [][]Type) []string {
	targets, ok := ts.callDests[ce]
	if !ok {
		return nil
	}

	arity := 0
	for _, types := range argTypes {
		arity += len(types)
	}
	template, ok := ts.ScriptCompiler.Compiler.CodeCompiler.lookupFuncTemplate(ce.Function.Value, arity)
	if !ok {
		return nil
	}

	var dests []string
	for _, target := range targets[:min(len(targets), len(template.Outputs))] {
		dests = append(dests, target.Value)
	}
	return dests
}

// callScopedArrayRangeType returns the internal parameter type for a bare array
// selection and the yielded type seen by the function body. A selection whose
// array reads one of dests, the bindings the call writes, declines: the caller's
// loop reads their current values on each iteration, where the descriptor would
// keep the array the call started with (#113).
func (ts *TypeSolver) callScopedArrayRangeType(expr ast.Expression, dests []string) (ArrayRange, Type, bool) {
	ax, ok := expr.(*ast.ArrayRangeExpression)
	if !ok {
		return ArrayRange{}, nil, false
	}

	arrInfo := ts.ExprCache[key(ts.FuncNameMangled, ax.Array)]
	idxInfo := ts.ExprCache[key(ts.FuncNameMangled, ax.Range)]
	if arrInfo.HasRangeDrivers() || len(arrInfo.OutTypes) != 1 || len(idxInfo.OutTypes) != 1 {
		return ArrayRange{}, nil, false
	}

	arrType, arrayOK := arrInfo.OutTypes[0].(Array)
	rangeType, rangeOK := idxInfo.OutTypes[0].(Range)
	if !arrayOK || !rangeOK || !ts.isBareRangeExpr(ax.Range, nil) || ts.readsBinding(ax.Array, dests) {
		return ArrayRange{}, nil, false
	}
	return ArrayRange{Array: arrType, Range: rangeType}, arrayIndexResultType(arrType), true
}

// readsBinding reports whether expr reads one of bindings, directly or through
// a string's format markers.
func (ts *TypeSolver) readsBinding(expr ast.Expression, bindings []string) bool {
	switch e := expr.(type) {
	case *ast.Identifier:
		return slices.Contains(bindings, e.Value)
	case *ast.StringLiteral:
		mains, specs := formatMarkerIdentifiers(e.Token.Literal, ts.isDefined)
		for _, name := range slices.Concat(mains, specs) {
			if slices.Contains(bindings, name) {
				return true
			}
		}
		return false
	}

	for _, child := range ast.ExprChildren(expr) {
		if ts.readsBinding(child, bindings) {
			return true
		}
	}
	return false
}

// collectCallArgs types arguments and builds arg type lists for function lookup.
// Uses the shared TypeExprsForIter for the core logic.
func (ts *TypeSolver) collectCallArgs(ce *ast.CallExpression, isRoot bool) (args []Type, innerArgs []Type, loopInside bool) {
	outerTypesPerArg, dests, loopInside := ts.TypeExprsForIter(ce, isRoot)

	// Build args and innerArgs from outer types
	// If loopInside=false, ALL range args become their inner type (loop outside)
	vars := ts.ScriptCompiler.Compiler.FuncCache[ts.FuncNameMangled].Vars
	for argIndex, outerTypes := range outerTypesPerArg {
		outerTypes = yieldedStorage(ts.ExprCache, ts.FuncNameMangled, vars, ce.Arguments[argIndex], outerTypes)

		if loopInside {
			if arrayRangeType, yieldedType, ok := ts.callScopedArrayRangeType(ce.Arguments[argIndex], dests); ok {
				args = append(args, arrayRangeType)
				innerArgs = append(innerArgs, yieldedType)
				continue
			}
		}

		for _, outerType := range outerTypes {
			innerType := outerType
			if outerType.Kind() == RangeKind {
				innerType = outerType.(Range).Iter
			}
			innerArgs = append(innerArgs, innerType)

			if loopInside {
				args = append(args, outerType)
			} else {
				args = append(args, innerType)
			}
		}
	}
	return
}

// yieldedStorage returns the types expr's slots are stored as: a slot that
// passes on a binding's stored value takes the binding's slot type in vars,
// and every other slot keeps its own. A call specializes its arguments on
// them, and an assignment and a value-position && or || type their copies by
// them. An expression with an invalid count records no slot modes to follow,
// so it keeps its own types.
func yieldedStorage(cache map[ExprKey]*ExprInfo, funcNameMangled string, vars map[string]Type, expr ast.Expression, own []Type) []Type {
	if cache[key(funcNameMangled, expr)].InvalidCount {
		return own
	}

	storage := slices.Clone(own)
	for i, ownType := range own {
		binding, ok := yieldedBinding(cache, funcNameMangled, expr, i)
		if !ok {
			continue
		}

		// Parameters and code constants are already typed by their storage. A
		// range the statement iterates passes on its element, not the range it
		// stores; any other resolved type can differ from its storage only in
		// ownership.
		slot, exists := vars[binding.Value]
		if exists && IsFullyResolvedType(ownType) && slot.Kind() == ownType.Kind() {
			storage[i] = slot
		}
	}
	return storage
}

// yieldedBinding returns the binding whose stored value slot i of expr passes
// on: the identifier itself, or what the left operand passes on for a scalar
// comparison slot in value position, which yields its LHS. A single-slot left
// repeats to every slot.
func yieldedBinding(cache map[ExprKey]*ExprInfo, funcNameMangled string, expr ast.Expression, slot int) (*ast.Identifier, bool) {
	for {
		switch e := expr.(type) {
		case *ast.Identifier:
			return e, true
		case *ast.InfixExpression:
			if !cache[key(funcNameMangled, e)].IsCondScalar(slot) {
				return nil, false
			}
			if len(cache[key(funcNameMangled, e.Left)].OutTypes) == 1 {
				slot = 0
			}
			expr = e.Left
		default:
			return nil, false
		}
	}
}

func (ts *TypeSolver) expectSingleArray(source ast.Expression, tok token.Token, context string) (Array, bool) {
	arrayTypes := ts.TypeExpression(source, false) // nested expression
	if len(arrayTypes) != 1 {
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: tok,
			Msg:   fmt.Sprintf("%s expects a single array value, got %d", context, len(arrayTypes)),
		})
		return Array{}, false
	}

	arrType, ok := arrayTypes[0].(Array)
	if ok || ts.awaitingType(arrayTypes[0]) {
		return arrType, ok
	}
	ts.Errors = append(ts.Errors, &token.CompileError{
		Token: tok,
		Msg:   fmt.Sprintf("%s target is not an array", context),
	})
	return Array{}, false
}

// lookupCallTemplate finds the function template and generates its mangled name.
// TODO: Currently only supports functions in the current module. When the module
// system is built, extend this to look up functions from imported packages and
// use the imported package's ModName/RelPath for mangling (not the caller's).
func (ts *TypeSolver) lookupCallTemplate(ce *ast.CallExpression, args []Type) (*ast.FuncStatement, string, bool) {
	compiler := ts.ScriptCompiler.Compiler
	template, ok := compiler.CodeCompiler.lookupFuncTemplate(ce.Function.Value, len(args))
	if !ok {
		cerr := &token.CompileError{
			Token: ce.Token,
			Msg:   undefinedFunction(ce.Function.Value),
		}
		ts.Errors = append(ts.Errors, cerr)
		return nil, "", false
	}

	cc := ts.ScriptCompiler.Compiler.CodeCompiler
	mangled := Mangle(cc.Compiler.MangledPath, ce.Function.Value, args)
	return template, mangled, true
}

func newFunc(name string, bodyArgs []Type, template *ast.FuncStatement) *FuncInfo {
	f := &FuncInfo{
		Sig: Func{
			Name:     name,
			Params:   bodyArgs,
			OutTypes: make([]Type, len(template.Outputs)),
		},
		Vars: make(map[string]Type),
	}
	for i := range f.Sig.OutTypes {
		f.Sig.OutTypes[i] = Unresolved{}
	}

	return f
}

func (ts *TypeSolver) InferFuncTypes(ce *ast.CallExpression, bodyArgs []Type, mangled string, template *ast.FuncStatement) *FuncInfo {
	// Fetch existing func cache entry (if any).
	f, ok := ts.ScriptCompiler.Compiler.FuncCache[mangled]

	// Create new Func if not cached (ok means recursive/previously seen call, reuse f)
	if !ok {
		limitError := ts.recLimit.check(mangled, template, ce.Function.Token)
		if limitError != nil {
			ts.Errors = append(ts.Errors, limitError)
		}

		f = newFunc(ce.Function.Value, bodyArgs, template)
		if ts.recLimit.hit {
			return f
		}

		// Cache before inference so recursive calls can reuse the partial specialization.
		ts.ScriptCompiler.Compiler.FuncCache[mangled] = f
	}
	if ts.recLimit.hit && !f.Settled {
		return f
	}

	// Inside a function - unresolved args are allowed (resolved in later passes)
	if ts.FuncNameMangled != ts.ScriptCompiler.ScriptMangled {
		ts.TypeFunc(mangled, template)
		if ts.firstUnresolved == nil && !f.AllTypesInferred() {
			ts.firstUnresolved = template
		}
		return f
	}

	// At script level, all arg types must be resolved before typing
	for i, arg := range bodyArgs {
		if IsFullyResolvedType(arg) {
			continue
		}
		ts.Errors = append(ts.Errors, &token.CompileError{
			Token: ce.Token,
			Msg:   fmt.Sprintf("Function in script called with unknown argument type. Func Name: %s. Argument #: %d", f.Sig.Name, i+1),
		})
		return f
	}
	ts.TypeScriptFunc(mangled, template, f)
	return f
}

// TypeScriptFunc blocks until the reachable function closure is stable.
func (ts *TypeSolver) TypeScriptFunc(mangled string, template *ast.FuncStatement, f *FuncInfo) []Type {
	errsAtEntry := len(ts.Errors)
	// Rewalk because resolved arguments can reveal new specializations, while
	// callers typed before their callees resolve retain stale body facts.
	for {
		ts.Converging = false
		ts.firstUnresolved = nil
		clear(ts.walkedFuncs)
		ts.TypeFunc(mangled, template)

		// Avoid duplicating deterministic diagnostics on later passes.
		if len(ts.Errors) > errsAtEntry {
			return f.Sig.OutTypes
		}

		// An unchanged complete pass refreshes body metadata against final signatures.
		if f.AllTypesInferred() && ts.firstUnresolved == nil && !ts.Converging {
			for mangled, walked := range ts.walkedFuncs {
				if !walked.info.AllTypesInferred() {
					panic(fmt.Sprintf("internal: cannot settle incomplete specialization %s", mangled))
				}
			}
			ts.settleSpecializationBatch()
			return f.Sig.OutTypes
		}

		if !ts.Converging {
			blamed := template
			if ts.firstUnresolved != nil {
				blamed = ts.firstUnresolved
			}
			ts.Errors = append(ts.Errors, &token.CompileError{
				Token: blamed.Token,
				Msg:   fmt.Sprintf("Function %s is not converging. Check for cyclic recursion and that each function has a base case", blamed.Token.Literal),
			})
			return f.Sig.OutTypes
		}
	}
}

// settleSpecializationBatch publishes the walked specializations atomically
// with respect to Settled: each is checked against its template's text range
// summary before any becomes visible as settled.
func (ts *TypeSolver) settleSpecializationBatch() {
	rangeBindings := ts.ScriptCompiler.Compiler.CodeCompiler.rangeBindings
	for _, walked := range ts.walkedFuncs {
		checkSettledRanges(rangeBindings[templateKey(walked.template)], walked.info)
	}

	for _, walked := range ts.walkedFuncs {
		walked.info.Settled = true
	}
}

// checkSettledRanges panics when a settled specialization types a binding as
// a Range where its template's text summary does not, or the reverse: the
// template checks classified the body's writes from that summary.
func checkSettledRanges(textRanges map[string]struct{}, info *FuncInfo) {
	for name, typ := range info.Vars {
		_, textRange := textRanges[name]
		if textRange != (typ.Kind() == RangeKind) {
			panic(fmt.Sprintf("internal: %s solves %q as %s, which disagrees with its template's text range summary", info.Sig.Name, name, typ))
		}
	}
}

// TypeFunc reports whether a specialization is resolved, walking it at most
// once per pass and skipping specializations already settled in the shared cache.
func (ts *TypeSolver) TypeFunc(mangled string, template *ast.FuncStatement) bool {
	f := ts.ScriptCompiler.Compiler.FuncCache[mangled]
	if f.Settled {
		return true
	}
	if _, ok := ts.walkedFuncs[mangled]; ok {
		return f.OutputTypesInferred()
	}
	ts.walkedFuncs[mangled] = walkedSpecialization{
		info:     f,
		template: template,
	}
	revision := ts.storageRevision
	previousSlots := ts.previousSlotTypes
	ts.previousSlotTypes = f.Vars
	f.Vars = make(map[string]Type)
	defer func() { ts.previousSlotTypes = previousSlots }()

	previousCycleStart := ts.recLimit.push(specializationFrame{
		mangled:  mangled,
		template: template,
	})
	defer ts.recLimit.pop(previousCycleStart)

	// Set FuncNameMangled so ExprCache entries are keyed to this function
	savedFuncNameMangled := ts.FuncNameMangled
	ts.FuncNameMangled = mangled
	defer func() { ts.FuncNameMangled = savedFuncNameMangled }()

	ts.TypeBlock(template, f)
	if revision != ts.storageRevision {
		ts.Converging = true
	}

	return f.OutputTypesInferred()
}

func (ts *TypeSolver) TypeBlock(template *ast.FuncStatement, f *FuncInfo) {
	PushScope(&ts.Scopes, FuncScope)
	defer PopScope(&ts.Scopes)

	for i, id := range template.Parameters {
		Put(ts.Scopes, id.Value, f.Sig.Params[i])
	}
	// Seed known outputs so rewalked body metadata matches lowering.
	for i, id := range template.Outputs {
		if !IsFullyResolvedType(f.Sig.OutTypes[i]) {
			continue
		}
		Put(ts.Scopes, id.Value, f.Sig.OutTypes[i])
		ts.recordBindingSlotType(id.Value, f.Sig.OutTypes[i])
	}

	oldErrs := len(ts.Errors)
	for _, stmt := range template.Body.Statements {
		ts.TypeStatement(stmt)
		if len(ts.Errors) > oldErrs {
			return
		}
	}

	readOutputs := ts.ScriptCompiler.Compiler.CodeCompiler.outputReads[templateKey(template)]
	for i, id := range template.Outputs {
		outArg, ok := Get(ts.Scopes, id.Value)
		if !ok {
			ce := &token.CompileError{
				Token: id.Token,
				Msg:   fmt.Sprintf("Should have either inferred type of output or marked it unresolved. Function %s. output argument: %s", f.Sig.Name, id.Value),
			}
			ts.Errors = append(ts.Errors, ce)
			return
		}

		if !IsFullyResolvedType(outArg) {
			continue
		}

		oldOutArg := f.Sig.OutTypes[i]
		if !bindingSlotCompatible(oldOutArg, outArg) {
			panic(fmt.Sprintf(
				"internal: function %s output %s changed incompatibly from %s to %s",
				f.Sig.Name, id.Value, oldOutArg.Mangle(), outArg.Mangle(),
			))
		}
		nextOutArg := mergeBindingSlotType(oldOutArg, outArg)
		// A read static-string output is solved as owned, the one widening
		// a shared caller can give it that a store converts; the rewalk then
		// retypes its reads and the calls they feed to match.
		if _, isRead := readOutputs[id.Value]; isRead && IsStrG(nextOutArg) {
			nextOutArg = StrH{}
		}
		ts.recordBindingSlotType(id.Value, nextOutArg)
		if TypeEqual(oldOutArg, nextOutArg) {
			continue
		}

		ts.Converging = true
		f.Sig.OutTypes[i] = nextOutArg
	}
}
