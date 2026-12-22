package compiler

import (
	"fmt"

	"github.com/thiremani/pluto/ast"
	"github.com/thiremani/pluto/pir"
	"github.com/thiremani/pluto/token"
	"tinygo.org/x/go-llvm"
)

type ArrayInfo struct {
	PtrName    string
	NewName    string
	ResizeName string
	SetName    string
	GetName    string
	LenName    string
	DataName   string
	StrName    string
	FormatName string
	PushName   string
}

type ArrayAccumulator struct {
	Vec       llvm.Value
	ElemType  Type
	ArrayType Array
	Info      ArrayInfo
}

var ArrayInfos = map[Kind]ArrayInfo{
	IntKind: {
		PtrName:    "PtArrayI64",
		NewName:    ARR_I64_NEW,
		ResizeName: ARR_I64_RESIZE,
		SetName:    ARR_I64_SET,
		GetName:    ARR_I64_GET,
		LenName:    ARR_I64_LEN,
		DataName:   ARR_I64_DATA,
		StrName:    ARR_I64_STR,
		FormatName: ARR_I64_FORMAT,
		PushName:   ARR_I64_PUSH,
	},
	FloatKind: {
		PtrName:    "PtArrayF64",
		NewName:    ARR_F64_NEW,
		ResizeName: ARR_F64_RESIZE,
		SetName:    ARR_F64_SET,
		GetName:    ARR_F64_GET,
		LenName:    ARR_F64_LEN,
		DataName:   ARR_F64_DATA,
		StrName:    ARR_F64_STR,
		FormatName: ARR_F64_FORMAT,
		PushName:   ARR_F64_PUSH,
	},
	StrKind: {
		PtrName:    "PtArrayStr",
		NewName:    ARR_STR_NEW,
		ResizeName: ARR_STR_RESIZE,
		SetName:    ARR_STR_SET,
		GetName:    ARR_STR_GET,
		LenName:    ARR_STR_LEN,
		DataName:   ARR_STR_DATA,
		StrName:    ARR_STR_STR,
		FormatName: ARR_STR_FORMAT,
		PushName:   ARR_STR_PUSH,
	},
}

// Values must match PtElementKind in runtime/array.h.
var runtimeElementKinds = map[Kind]uint64{
	IntKind:   0,
	FloatKind: 1,
	StrKind:   2,
}

func (c *Compiler) NewArrayAccumulator(arr Array) *ArrayAccumulator {
	info := ArrayInfos[arr.ElemType.Kind()]
	fnTy, fn := c.GetCFunc(info.NewName)
	vec := c.builder.CreateCall(fnTy, fn, nil, "range_arr_new")
	return &ArrayAccumulator{
		Vec:       vec,
		ElemType:  arr.ElemType,
		ArrayType: arr,
		Info:      info,
	}
}

// PushVal appends using kind-based runtime dispatch.
// Any future string flavor (e.g. StrS) auto-uses arr_str_push as long as
// Kind()==StrKind and the LLVM value is char* compatible.
func (c *Compiler) PushVal(acc *ArrayAccumulator, value *Symbol) {
	valSym := c.derefIfPointer(value, "")
	pushTy, pushFn := c.GetCFunc(acc.Info.PushName)
	c.callStatusChecked(pushTy, pushFn, []llvm.Value{acc.Vec, valSym.Val}, "range_arr_push")
}

// PushValOwn pushes a value to an array accumulator, transferring ownership for strings.
// Only use this for heap-allocated temporaries (e.g., str_concat results), NOT for
// identifiers or borrowed values which would leave the original variable dangling.
func (c *Compiler) PushValOwn(acc *ArrayAccumulator, value *Symbol) {
	valSym := c.derefIfPointer(value, "")

	// Use push_own only for heap strings. Other string flavors (e.g. StrG/StrS)
	// must be copied so future string kinds remain auto-supported via PushVal.
	if acc.ElemType.Kind() == StrKind && IsStrH(valSym.Type) {
		pushOwnTy, pushOwnFn := c.GetCFunc(ARR_STR_PUSH_OWN)
		c.callStatusChecked(pushOwnTy, pushOwnFn, []llvm.Value{acc.Vec, valSym.Val}, "range_arr_push_own")
		return
	}

	// Fallback to copy semantics for non-heap strings and value types.
	pushTy, pushFn := c.GetCFunc(acc.Info.PushName)
	c.callStatusChecked(pushTy, pushFn, []llvm.Value{acc.Vec, valSym.Val}, "range_arr_push")
}

func (c *Compiler) ArrayAccResult(acc *ArrayAccumulator) *Symbol {
	i8p := llvm.PointerType(c.Context.Int8Type(), 0)
	return &Symbol{
		Val:  c.builder.CreateBitCast(acc.Vec, i8p, "range_arr_result"),
		Type: acc.ArrayType,
	}
}

func (c *Compiler) CastArrayElem(val llvm.Value, from, to Type) llvm.Value {
	if from.Kind() == to.Kind() {
		return val
	}
	switch {
	case from.Kind() == IntKind && to.Kind() == FloatKind:
		// Safe: lossless widening conversion
		return c.builder.CreateSIToFP(val, c.Context.DoubleType(), "i64_to_f64")
	default:
		// Note: Float→Int cast is intentionally NOT supported here.
		// The type solver always promotes int→float to prevent lossy conversions.
		// If explicit conversion is needed in the future, add an int() function.
		panic(fmt.Sprintf("unsupported array element cast: %s -> %s", from.String(), to.String()))
	}
}

func (c *Compiler) CopyArrayInto(vec llvm.Value, src *Symbol, srcElem, resElem Type, offset llvm.Value, applyOffset bool) {
	length := c.ArrayLen(src, srcElem)
	r := c.rangeZeroToN(length)
	c.createLoop(r, func(iter llvm.Value) {
		dstIdx := iter
		if applyOffset {
			dstIdx = c.builder.CreateAdd(iter, offset, "concat_idx")
		}
		// Use borrowed get for internal copy - set will make its own copy for strings
		elem := c.ArrayGetBorrowed(src, srcElem, iter)
		elem = c.CastArrayElem(elem, srcElem, resElem)
		c.ArraySetForType(resElem, vec, dstIdx, elem)
	})
}

// ArrayBitCast casts an array value to the appropriate named opaque pointer type
func (c *Compiler) ArrayBitCast(arr llvm.Value, info ArrayInfo, name string) llvm.Value {
	pt := c.NamedOpaquePtr(info.PtrName)
	return c.builder.CreateBitCast(arr, pt, name)
}

func (c *Compiler) CreateArrayForType(elem Type, length llvm.Value) llvm.Value {
	info := ArrayInfos[elem.Kind()]

	// Create new array
	_, newFn := c.GetCFunc(info.NewName)
	vec := c.builder.CreateCall(c.GetFnType(info.NewName), newFn, nil, "arr_new")

	// Resize array
	_, rezFn := c.GetCFunc(info.ResizeName)
	switch elem.Kind() {
	case IntKind:
		zero := c.ConstI64(0)
		c.callStatusChecked(c.GetFnType(info.ResizeName), rezFn, []llvm.Value{vec, length, zero}, "arr_resize")
	case FloatKind:
		zero := c.ConstF64(0)
		c.callStatusChecked(c.GetFnType(info.ResizeName), rezFn, []llvm.Value{vec, length, zero}, "arr_resize")
	case StrKind:
		c.callStatusChecked(c.GetFnType(info.ResizeName), rezFn, []llvm.Value{vec, length}, "arr_resize")
	}

	return vec
}

func (c *Compiler) trapOnRuntimeError(status llvm.Value, name string) {
	zero := llvm.ConstInt(status.Type(), 0, false)
	ok := c.builder.CreateICmp(llvm.IntEQ, status, zero, name+"_ok")
	fn := c.builder.GetInsertBlock().Parent()
	failBlock := c.Context.AddBasicBlock(fn, name+"_fail")
	contBlock := c.Context.AddBasicBlock(fn, name+"_cont")
	c.builder.CreateCondBr(ok, contBlock, failBlock)

	c.builder.SetInsertPointAtEnd(failBlock)
	trapTy := llvm.FunctionType(c.Context.VoidType(), nil, false)
	trapFn := c.Module.NamedFunction("llvm.trap")
	if trapFn.IsNil() {
		trapFn = llvm.AddFunction(c.Module, "llvm.trap", trapTy)
	}
	c.builder.CreateCall(trapTy, trapFn, nil, "")
	c.builder.CreateUnreachable()

	c.builder.SetInsertPointAtEnd(contBlock)
}

func (c *Compiler) callStatusChecked(fnTy llvm.Type, fn llvm.Value, args []llvm.Value, name string) {
	status := c.builder.CreateCall(fnTy, fn, args, name)
	c.trapOnRuntimeError(status, name)
}

func (c *Compiler) ArraySetForType(elem Type, vec llvm.Value, idx llvm.Value, value llvm.Value) {
	info := ArrayInfos[elem.Kind()]

	if elem.Kind() == StrKind {
		fnTy, fn := c.GetCFunc(info.SetName)
		c.callStatusChecked(fnTy, fn, []llvm.Value{vec, idx, value}, "arr_str_set")
		return
	}

	fnTy, fn := c.GetCFunc(info.SetName)
	c.builder.CreateCall(fnTy, fn, []llvm.Value{vec, idx, value}, "")
}

// ArraySetOwnForType sets an array element, taking ownership of the value for strings.
// For strings, this uses arr_str_set_own which avoids the duplicate strdup.
// For value types (int, float), this is identical to ArraySetForType.
func (c *Compiler) ArraySetOwnForType(elem Type, vec llvm.Value, idx llvm.Value, value llvm.Value) {
	info := ArrayInfos[elem.Kind()]

	// For strings, use set_own to transfer ownership without duplicating
	if elem.Kind() == StrKind {
		setOwnTy, setOwnFn := c.GetCFunc(ARR_STR_SET_OWN)
		c.builder.CreateCall(setOwnTy, setOwnFn, []llvm.Value{vec, idx, value}, "")
		return
	}

	// For value types, regular set is fine
	fnTy, fn := c.GetCFunc(info.SetName)
	c.builder.CreateCall(fnTy, fn, []llvm.Value{vec, idx, value}, "")
}

func (c *Compiler) ArrayLen(arr *Symbol, elem Type) llvm.Value {
	info := ArrayInfos[elem.Kind()]
	arrayType := arr.Type.(Array)
	cast := c.ArrayBitCast(c.arrayDataValue(arr.Val, arrayType), info, "arrp")
	fnTy, fn := c.GetCFunc(info.LenName)
	return c.builder.CreateCall(fnTy, fn, []llvm.Value{cast}, "len")
}

// ArrayData returns the address of an array's element buffer, which is null
// until the array holds an element.
func (c *Compiler) ArrayData(arr *Symbol, elem Type) llvm.Value {
	info := ArrayInfos[elem.Kind()]
	arrayType := arr.Type.(Array)
	cast := c.ArrayBitCast(c.arrayDataValue(arr.Val, arrayType), info, "arrp")
	fnTy, fn := c.GetCFunc(info.DataName)
	return c.builder.CreateCall(fnTy, fn, []llvm.Value{cast}, "array_elements")
}

func (c *Compiler) ArrayGet(arr *Symbol, elem Type, idx llvm.Value) llvm.Value {
	info := ArrayInfos[elem.Kind()]
	arrayType := arr.Type.(Array)
	cast := c.ArrayBitCast(c.arrayDataValue(arr.Val, arrayType), info, "arrp")
	fnTy, fn := c.GetCFunc(info.GetName)
	return c.builder.CreateCall(fnTy, fn, []llvm.Value{cast, idx}, "get")
}

// ArrayGetBorrowed returns a borrowed reference to an array element.
// For string arrays, this avoids the strdup that ArrayGet performs.
// For int/float arrays, this is identical to ArrayGet (value types have no ownership).
// Use this for internal operations where the value is immediately passed to set/push.
func (c *Compiler) ArrayGetBorrowed(arr *Symbol, elem Type, idx llvm.Value) llvm.Value {
	info := ArrayInfos[elem.Kind()]
	arrayType := arr.Type.(Array)
	cast := c.ArrayBitCast(c.arrayDataValue(arr.Val, arrayType), info, "arrp")

	// For strings, use the borrow function to avoid unnecessary strdup
	if elem.Kind() == StrKind {
		fnTy, fn := c.GetCFunc(ARR_STR_BORROW)
		return c.builder.CreateCall(fnTy, fn, []llvm.Value{cast, idx}, "borrow")
	}

	// For value types (int, float), regular get is fine - no ownership issues
	fnTy, fn := c.GetCFunc(info.GetName)
	return c.builder.CreateCall(fnTy, fn, []llvm.Value{cast, idx}, "get")
}

// Array compilation functions

// compileArrayExpression materializes a bracket literal according to its solved
// Array or Table type.
func (c *Compiler) compileArrayExpression(e *ast.ArrayLiteral, _ []*ast.Identifier) []*Symbol {
	lit, info := c.resolveArrayLiteralRewrite(e)
	switch typ := info.OutTypes[0].(type) {
	case Array:
		return []*Symbol{c.compileArray(lit, info, typ, nil, nil)}
	case Table:
		return []*Symbol{c.compileTable(lit, typ)}
	default:
		c.Errors = append(c.Errors, &token.CompileError{
			Token: lit.Tok(),
			Msg:   fmt.Sprintf("unsupported bracket literal type %s", typ.String()),
		})
		return nil
	}
}

func (c *Compiler) compileArray(
	lit *ast.ArrayLiteral,
	info *ExprInfo,
	arrayType Array,
	gateRanges []*RangeInfo,
	condExprs []ast.Expression,
) *Symbol {
	if len(lit.Rows) == 0 {
		// An empty literal's value does not depend on the statement's ranges.
		return c.compileScalarArray(lit, info, nil, nil)
	}
	ranges := mergeUses(gateRanges, info.CollectRanges)
	if !arrayLiteralHasArrayCells(lit, arrayType) {
		return c.compileScalarArray(lit, info, ranges, condExprs)
	}
	return c.compileStackedArray(lit, arrayType, ranges, condExprs)
}

func isInlineArrayCollector(lit *ast.ArrayLiteral) bool {
	return !lit.Block && len(lit.Headers) == 0 && len(lit.Rows) == 1
}

func arrayLiteralLayoutShape(lit *ast.ArrayLiteral) []uint64 {
	if !lit.Block {
		if len(lit.Rows) == 0 {
			return []uint64{0}
		}
		return []uint64{uint64(len(lit.Rows[0]))}
	}

	columns := uint64(0)
	if len(lit.Rows) > 0 {
		columns = uint64(len(lit.Rows[0]))
	}
	return []uint64{uint64(len(lit.Rows)), columns}
}

func arrayLiteralHasArrayCells(lit *ast.ArrayLiteral, arrayType Array) bool {
	return arrayType.Rank > len(arrayLiteralLayoutShape(lit))
}

// resolveArrayLiteralRewrite retrieves the potentially rewritten array literal and its ExprInfo.
// The type solver may rewrite array literals to replace range expressions with temporary iterators.
func (c *Compiler) resolveArrayLiteralRewrite(e *ast.ArrayLiteral) (*ast.ArrayLiteral, *ExprInfo) {
	lit := e
	info := c.ExprCache[key(c.FuncNameMangled, e)]

	// Check if the expression was rewritten by the type solver
	if rew, ok := info.Rewrite.(*ast.ArrayLiteral); ok {
		lit = rew
	}

	// Use the rewritten literal's cache entry if available
	if alt, ok := c.ExprCache[key(c.FuncNameMangled, lit)]; ok && alt != nil {
		info = alt
	}

	return lit, info
}

func (c *Compiler) compileFixedArrayLiteral(lit *ast.ArrayLiteral, arrayType Array, dimensions []llvm.Value) *Symbol {
	cellCount := 0
	for _, row := range lit.Rows {
		cellCount += len(row)
	}
	if cellCount == 0 {
		return &Symbol{Type: arrayType, Val: c.createArrayValue(llvm.Value{}, dimensions, arrayType)}
	}

	data := c.CreateArrayForType(arrayType.ElemType, c.ConstI64(uint64(cellCount)))
	index := 0
	for _, row := range lit.Rows {
		for _, cell := range row {
			cellIndex := c.ConstI64(uint64(index))
			c.compileArrayLiteralCell(cell, arrayType.ElemType, func(cellSlot *Symbol) bool {
				return c.setArrayCellSlot(data, cellIndex, cellSlot, arrayType.ElemType)
			})
			index++
		}
	}

	return &Symbol{Type: arrayType, Val: c.createArrayValue(data, dimensions, arrayType)}
}

func (c *Compiler) withCollectorDomain(ranges []*RangeInfo, probe ast.Expression, condExprs []ast.Expression, body func()) {
	c.withCondRangeLoop(
		ranges,
		condExprs,
		[]ast.Expression{probe},
		"collect_cond_guard",
		"collect_cond_if",
		"collect_cond_cont",
		body,
	)
}

func (c *Compiler) compileArrayLiteralWithLoops(lit *ast.ArrayLiteral, info *ExprInfo, ranges []*RangeInfo, condExprs []ast.Expression) *Symbol {
	arr := info.OutTypes[0].(Array)
	elemType := arr.ElemType
	acc := c.NewArrayAccumulator(arr)

	c.withCollectorDomain(ranges, lit, condExprs, func() {
		for _, cell := range lit.Rows[0] {
			c.appendArrayLiteralCell(acc, cell, elemType)
		}
	})

	return c.ArrayAccResult(acc)
}

func (c *Compiler) compileScalarArray(lit *ast.ArrayLiteral, info *ExprInfo, ranges []*RangeInfo, condExprs []ast.Expression) *Symbol {
	if len(ranges) == 0 && len(condExprs) == 0 {
		arrayType := info.OutTypes[0].(Array)
		var dimensions []llvm.Value
		if arrayType.Rank > 1 {
			dimensions = make([]llvm.Value, 0, len(info.ArrayShape))
			for _, dimension := range info.ArrayShape {
				dimensions = append(dimensions, c.ConstI64(dimension))
			}
		}
		return c.compileFixedArrayLiteral(lit, arrayType, dimensions)
	}
	return c.compileArrayLiteralWithLoops(lit, info, ranges, condExprs)
}

// withPendingLiteralRanges resolves the solver rewrite on a literal, then
// iterates only the literal ranges still pending in the current outer context.
// This is used by top-level ranged accumulation, not by internal collection
// materialization.
func (c *Compiler) withPendingLiteralRanges(lit *ast.ArrayLiteral, body func(*ast.ArrayLiteral)) {
	resolved, literalInfo := c.resolveArrayLiteralRewrite(lit)
	if len(literalInfo.CollectRanges) == 0 {
		body(resolved)
		return
	}
	c.withLoopNestVersioned(literalInfo.CollectRanges, []ast.Expression{resolved}, func() { body(resolved) })
}

// compileArrayLiteralCell evaluates one array-literal cell through a seeded
// slot. Conditional skips and OOB paths simply leave the seed in place, so each
// sink receives exactly one value for this cell occurrence. The sink returns
// true when it consumed the slot's owned value.
func (c *Compiler) compileArrayLiteralCell(cell ast.Expression, elemType Type, consumeCellSlot func(*Symbol) bool) {
	cellSlot := c.newArrayCellSlot(elemType)

	c.pushBoundsGuard("array_cell_bounds_guard")
	defer c.popBoundsGuard()

	c.withArrayLiteralCellMode(func() {
		c.compileCondExprValue(cell, func() {
			errorsBefore := len(c.Errors)
			vals := c.compileExpression(cell, nil)
			if len(vals) == 0 {
				// Only an error from this lowering explains the missing value;
				// leave the seed in place so that diagnostic can surface.
				if len(c.Errors) > errorsBefore {
					return
				}
				panic("internal: array cell lowering produced no value and recorded no error")
			}
			c.storeArrayCellSlotWhenInBounds(cellSlot, vals, cell, llvm.Value{})
		})
	})

	if !consumeCellSlot(cellSlot) {
		c.freeSymbolValue(cellSlot, "array_cell_cleanup")
	}
}

func (c *Compiler) withArrayLiteralCellMode(body func()) {
	ctx := c.currentStmtCtx()
	if ctx == nil {
		body()
		return
	}

	ctx.arrayLitCellDepth++
	defer func() {
		ctx.arrayLitCellDepth--
	}()
	body()
}

func (c *Compiler) newArrayCellSlot(elemType Type) *Symbol {
	name := fmt.Sprintf("celltmp_%d", c.tmpCounter)
	c.tmpCounter++
	return c.makeTempOutput(name, arrayCellSlotType(elemType), false, nil)
}

func arrayCellSlotType(elemType Type) Type {
	if elemType.Kind() == StrKind {
		return StrH{}
	}
	return elemType
}

func (c *Compiler) appendArrayLiteralCell(acc *ArrayAccumulator, cell ast.Expression, elemType Type) {
	c.compileArrayLiteralCell(cell, elemType, func(cellSlot *Symbol) bool {
		return c.pushArrayCellSlot(acc, cellSlot, elemType)
	})
}

// appendArrayLiteral pushes each cell of a single literal into an
// accumulator with per-cell bounds guards.
func (c *Compiler) appendArrayLiteral(acc *ArrayAccumulator, lit *ast.ArrayLiteral) {
	elemType := acc.ElemType
	c.withPendingLiteralRanges(lit, func(resolved *ast.ArrayLiteral) {
		for _, cell := range resolved.Rows[0] {
			c.appendArrayLiteralCell(acc, cell, elemType)
		}
	})
}

// storeArrayCellSlotWhenInBounds stores the cell's value unless a bounds check
// failed. An array-valued cell passes yieldedSlot to learn whether it stored.
func (c *Compiler) storeArrayCellSlotWhenInBounds(
	cellSlot *Symbol,
	vals []*Symbol,
	cell ast.Expression,
	yieldedSlot llvm.Value,
) {
	slotElemType := cellSlot.Type.(Ptr).Elem
	store := func() {
		cellValue := c.derefIfPointer(vals[0], "")
		if cellValue.Type.Kind() != slotElemType.Kind() {
			cellValue = &Symbol{
				Val:  c.CastArrayElem(cellValue.Val, cellValue.Type, slotElemType),
				Type: slotElemType,
			}
		}
		valueToStore := c.deepCopyIfNeeded(cellValue)
		c.freeSymbolValue(cellSlot, "array_cell_old")
		c.storeSymbolToSlot(cellSlot, valueToStore, slotElemType, "array_cell_store")
		c.freeTemporary(cell, vals)
		if !yieldedSlot.IsNil() {
			c.setArrayCellYielded(yieldedSlot, 1)
		}
	}

	if !c.withActiveBoundsGuard(
		"array_cell_bounds_ok",
		"array_cell_store",
		"array_cell_skip",
		"array_cell_cont",
		store,
		func() {
			c.freeTemporary(cell, vals)
		},
	) {
		store()
	}
}

func (c *Compiler) setArrayCellSlot(vec llvm.Value, idx llvm.Value, cellSlot *Symbol, elemType Type) bool {
	cellValue := c.derefIfPointer(cellSlot, "array_cell_value")
	if cellValue.Type.Kind() != elemType.Kind() {
		cellValue = &Symbol{
			Val:  c.CastArrayElem(cellValue.Val, cellValue.Type, elemType),
			Type: elemType,
		}
	}

	if elemType.Kind() == StrKind {
		c.ArraySetOwnForType(elemType, vec, idx, cellValue.Val)
		return true
	}

	c.ArraySetForType(elemType, vec, idx, cellValue.Val)
	return false
}

func (c *Compiler) pushArrayCellSlot(acc *ArrayAccumulator, cellSlot *Symbol, elemType Type) bool {
	cellValue := c.derefIfPointer(cellSlot, "array_cell_value")
	if elemType.Kind() == StrKind {
		c.pushAccumCellValue(acc, cellValue, true, elemType)
		return true
	}
	c.pushAccumCellValue(acc, cellValue, false, elemType)
	return false
}

// pushAccumCellValue appends one accumulated cell value, handling element casts
// and string ownership transfer.
func (c *Compiler) pushAccumCellValue(acc *ArrayAccumulator, valSym *Symbol, isTemp bool, elemType Type) {
	val := valSym.Val
	valType := valSym.Type // Preserve original type for ownership info
	if valSym.Type.Kind() != elemType.Kind() {
		val = c.CastArrayElem(val, valSym.Type, elemType)
		valType = elemType // Cast changes the type
	}

	sym := &Symbol{Val: val, Type: valType}

	switch elemType.Kind() {
	case IntKind, FloatKind:
		c.PushVal(acc, sym)
		return
	case StrKind:
		// For strings, copy by default (works for StrG, StrH, and future string
		// flavors like StrS). Transfer ownership only for heap temporaries.
		if IsStrH(valType) && isTemp {
			c.PushValOwn(acc, sym)
			return
		}
		c.PushVal(acc, sym)
		return
	default:
		// Fail fast for new composite/heap-owning element kinds until explicit
		// ownership policy is defined (e.g., struct/stack-array element support).
		panic(fmt.Sprintf("unsupported accumulator element type: %s", elemType))
	}
}

// Array operation functions

// arrayPairShape returns the flat iteration length and dimensions for a zipped
// pair. Every dimension is limited to the shorter corresponding dimension.
func (c *Compiler) arrayPairShape(left *Symbol, right *Symbol) (llvm.Value, []llvm.Value) {
	dimensions := c.zipDimensions(c.arrayDimensions(left), c.arrayDimensions(right))

	length := dimensions[0]
	for _, dimension := range dimensions[1:] {
		length = c.builder.CreateMul(length, dimension, "array_zip_len")
	}
	return length, dimensions
}

func (c *Compiler) zipDimensions(left, right []llvm.Value) []llvm.Value {
	dimensions := make([]llvm.Value, len(left))
	for i := range left {
		dimensions[i] = c.builder.CreateSelect(
			c.builder.CreateICmp(llvm.IntULT, left[i], right[i], "cmp_array_dimension"),
			left[i], right[i], "min_array_dimension",
		)
	}
	return dimensions
}

func (c *Compiler) arrayStrides(dimensions []llvm.Value) []llvm.Value {
	strides := make([]llvm.Value, len(dimensions))
	stride := c.ConstI64(1)
	for i := len(dimensions) - 1; i >= 0; i-- {
		strides[i] = stride
		if i > 0 {
			stride = c.builder.CreateMul(stride, dimensions[i], "array_stride")
		}
	}
	return strides
}

func (c *Compiler) arrayPairIndices(iter llvm.Value, resultStrides, leftStrides, rightStrides []llvm.Value) (llvm.Value, llvm.Value) {
	remaining := iter
	leftIndex := c.ConstI64(0)
	rightIndex := c.ConstI64(0)
	for i, resultStride := range resultStrides {
		coordinate := remaining
		if i < len(resultStrides)-1 {
			coordinate = c.builder.CreateUDiv(remaining, resultStride, "array_zip_coordinate")
			remaining = c.builder.CreateURem(remaining, resultStride, "array_zip_remainder")
		}

		leftOffset := c.builder.CreateMul(coordinate, leftStrides[i], "array_zip_left_offset")
		rightOffset := c.builder.CreateMul(coordinate, rightStrides[i], "array_zip_right_offset")
		leftIndex = c.builder.CreateAdd(leftIndex, leftOffset, "array_zip_left_index")
		rightIndex = c.builder.CreateAdd(rightIndex, rightOffset, "array_zip_right_index")
	}
	return leftIndex, rightIndex
}

// forEachArrayPair iterates element-wise over an array LHS and either an array
// or scalar RHS. zipDimensions maps a rank-N array pair's result coordinates
// into each source buffer; it is nil when the RHS is scalar.
func (c *Compiler) forEachArrayPair(
	left *Symbol,
	right *Symbol,
	loopLen llvm.Value,
	zipDimensions []llvm.Value,
	body func(iter llvm.Value, leftSym *Symbol, rightSym *Symbol),
) {
	leftElem := left.Type.(Array).ElemType
	rightIsArray := right.Type.Kind() == ArrayKind
	var rightElem Type
	var resultStrides, leftStrides, rightStrides []llvm.Value
	if rightIsArray {
		rightElem = right.Type.(Array).ElemType
		if len(zipDimensions) > 1 {
			resultStrides = c.arrayStrides(zipDimensions)
			leftStrides = c.arrayStrides(c.arrayDimensions(left))
			rightStrides = c.arrayStrides(c.arrayDimensions(right))
		}
	}

	r := c.rangeZeroToN(loopLen)
	c.createLoop(r, func(iter llvm.Value) {
		leftIndex := iter
		rightIndex := iter
		if len(resultStrides) > 0 {
			leftIndex, rightIndex = c.arrayPairIndices(iter, resultStrides, leftStrides, rightStrides)
		}

		leftVal := c.ArrayGetBorrowed(left, leftElem, leftIndex)
		leftSym := &Symbol{Val: leftVal, Type: leftElem}

		currentRight := right
		if rightIsArray {
			rightVal := c.ArrayGetBorrowed(right, rightElem, rightIndex)
			currentRight = &Symbol{Val: rightVal, Type: rightElem}
		}

		body(iter, leftSym, currentRight)
	})
}

func (c *Compiler) arrayValueSymbol(data llvm.Value, arrayType Array, dimensions []llvm.Value) *Symbol {
	return &Symbol{
		Type: arrayType,
		Val:  c.createArrayValue(data, dimensions, arrayType),
	}
}

func (c *Compiler) compileArrayArrayInfix(op string, left *Symbol, right *Symbol, resElem Type) *Symbol {
	leftArrType := left.Type.(Array)
	rightArrType := right.Type.(Array)

	leftElem := leftArrType.ElemType
	rightElem := rightArrType.ElemType

	// Array concatenation: arr1 ⊕ arr2
	if op == token.SYM_CONCAT {
		return c.compileArrayConcat(left, right, leftElem, rightElem, resElem)
	}

	// Element-wise array operation: arr1 op arr2. Zip every dimension to
	// its minimum without implicit padding or invented data.
	loopLen, dimensions := c.arrayPairShape(left, right)
	arrayType := Array{ElemType: resElem, Rank: leftArrType.Rank}
	resVec := c.CreateArrayForType(resElem, loopLen)
	c.forEachArrayPair(left, right, loopLen, dimensions, func(iter llvm.Value, leftSym *Symbol, rightSym *Symbol) {
		// compileInfix reads values and produces a new result
		computed := c.compileInfix(op, leftSym, rightSym, resElem)

		// Convert to result element type if needed
		resultVal := computed.Val
		if computed.Type.Kind() == IntKind && resElem.Kind() == FloatKind {
			resultVal = c.builder.CreateSIToFP(computed.Val, c.Context.DoubleType(), "cast_to_resElem")
		}

		// Use set_own for strings to transfer ownership without double-strdup
		c.ArraySetOwnForType(resElem, resVec, iter, resultVal)
	})

	// Return result array
	return c.arrayValueSymbol(resVec, arrayType, dimensions)
}

func (c *Compiler) compileArrayConcat(left *Symbol, right *Symbol, leftElem Type, rightElem Type, resElem Type) *Symbol {
	// Array concatenation: arr1 ⊕ arr2
	// Result is [arr1..., arr2...]
	arrayType := Array{ElemType: resElem, Rank: left.Type.(Array).Rank}
	var dimensions []llvm.Value
	if arrayType.Rank > 1 {
		dimensions = c.concatDimensions(left, right)
	}
	// Get lengths of both arrays
	leftLen := c.ArrayLen(left, leftElem)
	rightLen := c.ArrayLen(right, rightElem)

	// Calculate total length
	totalLen := c.builder.CreateAdd(leftLen, rightLen, "concat_len")

	// Create new array with total length
	resVec := c.CreateArrayForType(resElem, totalLen)

	// Copy left array elements
	c.CopyArrayInto(resVec, left, leftElem, resElem, llvm.Value{}, false)

	// Copy right array elements with offset
	c.CopyArrayInto(resVec, right, rightElem, resElem, leftLen, true)

	return c.arrayValueSymbol(resVec, arrayType, dimensions)
}

// concatDimensions returns the shape of left ⊕ right: the outer lengths add, and
// the inner shape is a nonempty side's, which both nonempty sides must share. A
// failed guard around the concatenation means its result won't be used and a
// side may be a placeholder, so then, like a divide's zero check, the shape
// check stops nothing, and the outer length is 0 so later operations read none
// of the data.
func (c *Compiler) concatDimensions(left, right *Symbol) []llvm.Value {
	leftDims := c.arrayDimensions(left)
	rightDims := c.arrayDimensions(right)
	zero := c.ConstI64(0)
	leftNonEmpty := c.builder.CreateICmp(llvm.IntNE, leftDims[0], zero, "concat_left_nonempty")
	rightNonEmpty := c.builder.CreateICmp(llvm.IntNE, rightDims[0], zero, "concat_right_nonempty")
	checked := c.builder.CreateAnd(leftNonEmpty, rightNonEmpty, "concat_both_nonempty")
	passed, canFail := c.activeBoundsGuardValue("concat_guard")
	if canFail {
		checked = c.builder.CreateAnd(checked, passed, "concat_checked")
	}
	c.requireSameArrayShapeWhen(checked, leftDims[1:], rightDims[1:], "concat_inner_shape")

	useRightShape := c.builder.CreateAnd(c.builder.CreateNot(leftNonEmpty, "concat_left_empty"), rightNonEmpty, "concat_use_right_shape")
	outerLen := c.builder.CreateAdd(leftDims[0], rightDims[0], "concat_outer_len")
	if canFail {
		outerLen = c.builder.CreateSelect(passed, outerLen, zero, "concat_outer_used")
	}
	outerFits := c.builder.CreateICmp(llvm.IntSGE, outerLen, zero, "concat_outer_fits")
	c.abortOnFalse(outerFits, ARRAY_DIM_OVERFLOW, leftDims[0], rightDims[0], "concat_outer")

	dimensions := []llvm.Value{outerLen}
	for i := 1; i < len(leftDims); i++ {
		dimensions = append(dimensions, c.builder.CreateSelect(useRightShape, rightDims[i], leftDims[i], "concat_inner_dimension"))
	}
	return dimensions
}

func (c *Compiler) compileArrayScalarInfix(op string, arr *Symbol, scalar *Symbol, resElem Type, arrayOnLeft bool) *Symbol {
	arrType := arr.Type.(Array)
	arrElem := arrType.ElemType
	loopLen := c.ArrayLen(arr, arrElem)
	dimensions := c.arrayValueDimensions(arr)
	resVec := c.CreateArrayForType(resElem, loopLen)
	c.forEachArrayPair(arr, scalar, loopLen, nil, func(iter llvm.Value, elemSym *Symbol, scalarSym *Symbol) {
		// Respect the original operand order for non-commutative operations
		var computed *Symbol
		if arrayOnLeft {
			computed = c.compileInfix(op, elemSym, scalarSym, resElem)
		} else {
			computed = c.compileInfix(op, scalarSym, elemSym, resElem)
		}

		// Convert to result element type if needed
		resultVal := computed.Val
		if computed.Type.Kind() == IntKind && resElem.Kind() == FloatKind {
			resultVal = c.builder.CreateSIToFP(computed.Val, c.Context.DoubleType(), "cast_to_resElem")
		}

		// Use set_own for strings to transfer ownership without double-strdup
		c.ArraySetOwnForType(resElem, resVec, iter, resultVal)
	})

	return c.arrayValueSymbol(resVec, Array{ElemType: resElem, Rank: arrType.Rank}, dimensions)
}

// compileArrayMask dispatches value-position comparison masking when at least one
// operand is an array. Each position yields the LHS element where the comparison
// holds, otherwise 0 — preserving length and position (a 0 marks a failed compare,
// never a dropped element). This is Pluto's scalar "comparison yields LHS-or-0"
// applied per element. Array-array zips every dimension to its minimum;
// array-scalar uses the array's shape and broadcasts the scalar.
func (c *Compiler) compileArrayMask(op string, left *Symbol, right *Symbol, expected Type) *Symbol {
	l := c.derefIfPointer(left, "")
	r := c.derefIfPointer(right, "")
	resElem := expected.(Array).ElemType

	if l.Type.Kind() == ArrayKind && r.Type.Kind() == ArrayKind {
		return c.compileArrayArrayMask(op, l, r, resElem)
	}
	if l.Type.Kind() == ArrayKind {
		return c.compileArrayScalarMask(op, l, r, resElem, true)
	}
	if r.Type.Kind() == ArrayKind {
		return c.compileArrayScalarMask(op, r, l, resElem, false)
	}
	panic(fmt.Sprintf("compileArrayMask expects at least one array operand, got %s and %s", l.Type, r.Type))
}

// maskStore writes lhs into resVec[iter] when cond holds; on failure it leaves the
// slot at its preallocated zero (0 for numbers, "" for strings), realizing
// `cond ? lhs : 0` per cell. The set copies the (borrowed) element, so the source
// array keeps ownership and the result owns an independent copy.
func (c *Compiler) maskStore(resElem Type, resVec llvm.Value, iter llvm.Value, lhs *Symbol, cond llvm.Value) {
	setBlock, contBlock := c.createIfCont(cond, "mask_set", "mask_cont")

	c.builder.SetInsertPointAtEnd(setBlock)
	c.ArraySetForType(resElem, resVec, iter, lhs.Val)
	c.builder.CreateBr(contBlock)

	c.builder.SetInsertPointAtEnd(contBlock)
}

func (c *Compiler) compileArrayArrayMask(op string, left *Symbol, right *Symbol, resElem Type) *Symbol {
	loopLen, dimensions := c.arrayPairShape(left, right)
	arrayType := Array{ElemType: resElem, Rank: left.Type.(Array).Rank}
	resVec := c.CreateArrayForType(resElem, loopLen)
	c.forEachArrayPair(left, right, loopLen, dimensions, func(iter llvm.Value, leftSym *Symbol, rightSym *Symbol) {
		lhs, cond := c.compareScalars(op, leftSym, rightSym)
		c.maskStore(resElem, resVec, iter, lhs, cond)
	})

	return c.arrayValueSymbol(resVec, arrayType, dimensions)
}

func (c *Compiler) compileArrayScalarMask(op string, arr *Symbol, scalar *Symbol, resElem Type, arrayOnLeft bool) *Symbol {
	arrType := arr.Type.(Array)
	arrElem := arrType.ElemType
	loopLen := c.ArrayLen(arr, arrElem)
	dimensions := c.arrayValueDimensions(arr)
	resVec := c.CreateArrayForType(resElem, loopLen)
	c.forEachArrayPair(arr, scalar, loopLen, nil, func(iter llvm.Value, elemSym *Symbol, scalarSym *Symbol) {
		// Preserve operand order for non-commutative comparisons. The masked value
		// is always the comparison's LHS (the array element, or the scalar when it
		// is on the left), which compareScalars returns alongside the result.
		leftSym, rightSym := elemSym, scalarSym
		if !arrayOnLeft {
			leftSym, rightSym = scalarSym, elemSym
		}
		lhs, cond := c.compareScalars(op, leftSym, rightSym)
		c.maskStore(resElem, resVec, iter, lhs, cond)
	})

	return c.arrayValueSymbol(resVec, Array{ElemType: resElem, Rank: arrType.Rank}, dimensions)
}

func (c *Compiler) compileArrayUnaryPrefix(op string, arr *Symbol, result Array) *Symbol {
	arrType := arr.Type.(Array)
	elem := arrType.ElemType
	resElem := result.ElemType
	n := c.ArrayLen(arr, elem)
	dimensions := c.arrayValueDimensions(arr)
	resVec := c.CreateArrayForType(resElem, n)

	r := c.rangeZeroToN(n)
	c.createLoop(r, func(iter llvm.Value) {
		idx := iter
		// Use borrowed get - compilePrefix reads value and produces new result
		v := c.ArrayGetBorrowed(arr, elem, idx)
		opSym := &Symbol{Val: v, Type: elem}
		computed := c.compilePrefix(op, opSym, resElem)

		// Convert to result element type if needed
		resultVal := computed.Val
		if computed.Type.Kind() == IntKind && resElem.Kind() == FloatKind {
			resultVal = c.builder.CreateSIToFP(computed.Val, c.Context.DoubleType(), "cast_to_resElem")
		}

		// Use set_own for strings to transfer ownership without double-strdup
		c.ArraySetOwnForType(resElem, resVec, idx, resultVal)
	})

	return c.arrayValueSymbol(resVec, result, dimensions)
}

// Array string conversion function

func (c *Compiler) arrayStrArg(s *Symbol) llvm.Value {
	arr := s.Type.(Array)
	if arr.Rank > 1 {
		return c.arrayNDStrArg(s)
	}
	elemType := arr.ElemType
	info, ok := ArrayInfos[elemType.Kind()]
	if !ok {
		panic("internal: unsupported array element kind for printing")
	}

	cast := c.ArrayBitCast(c.arrayDataValue(s.Val, arr), info, "arr_cast")
	fnTy, fn := c.GetCFunc(info.StrName)
	return c.builder.CreateCall(fnTy, fn, []llvm.Value{cast}, "arr_str")
}

func (c *Compiler) arrayFormatArg(s *Symbol, elementFormat string, dynamicArgs []*Symbol) llvm.Value {
	arr := s.Type.(Array)
	if arr.Rank > 1 {
		return c.arrayNDFormatArg(s, elementFormat, dynamicArgs)
	}
	info, ok := ArrayInfos[arr.ElemType.Kind()]
	if !ok {
		panic("internal: unsupported array element kind for formatting")
	}

	cast := c.ArrayBitCast(c.arrayDataValue(s.Val, arr), info, "arr_format_cast")
	formatArgs := append([]llvm.Value{cast}, c.elementFormatArgs(elementFormat, dynamicArgs)...)
	fnTy, fn := c.GetCFunc(info.FormatName)
	return c.builder.CreateCall(fnTy, fn, formatArgs, "arr_format")
}

// elementFormatArgs are the trailing arguments of every runtime element
// formatter: the element format, how many dynamic width and precision values
// it takes, and those values in format order, zero when absent.
func (c *Compiler) elementFormatArgs(elementFormat string, dynamicArgs []*Symbol) []llvm.Value {
	i32 := c.Context.Int32Type()
	zero := llvm.ConstInt(i32, 0, false)
	args := []llvm.Value{
		c.constCString(elementFormat),
		llvm.ConstInt(i32, uint64(len(dynamicArgs)), false),
		zero,
		zero,
	}
	for i, dynamicArg := range dynamicArgs {
		args[i+2] = c.formatCIntArg(dynamicArg, "array_format_size_i32")
	}
	return args
}

func (c *Compiler) compileArrayRangeOperands(expr *ast.ArrayRangeExpression) (*Symbol, *Symbol, Array) {
	arrayLoadName := ""
	if arrayIdent, ok := expr.Array.(*ast.Identifier); ok {
		arrayLoadName = arrayIdent.Value + "_load"
	}
	idxLoadName := ""
	if idxIdent, ok := expr.Range.(*ast.Identifier); ok {
		idxLoadName = idxIdent.Value + "_load"
	}

	arraySym := c.derefIfPointer(c.compileIndexedArray(expr.Array), arrayLoadName)
	idxSym := c.derefIfPointer(c.compileExpression(expr.Range, nil)[0], idxLoadName)
	arrType := arraySym.Type.(Array)
	return arraySym, idxSym, arrType
}

// compileIndexedArray compiles the array an index read takes its element from.
// A row that a binding owns is read in place, so reading a cell copies no row.
// One out of bounds has no elements, so every read of it fails its own check,
// and its own failure is recorded first, which skips a call in a cell's index.
func (c *Compiler) compileIndexedArray(expr ast.Expression) *Symbol {
	row, isRow := expr.(*ast.ArrayRangeExpression)
	if _, bound := pir.OwnerOf(expr); !isRow || !bound {
		return c.compileExpression(expr, nil)[0]
	}

	matrix, idxSym, arrType := c.compileArrayRangeOperands(row)
	index := c.normalizeArrayIndex(idxSym)
	dimensions := c.arrayDimensions(matrix)[1:]
	if !c.isFastAffineAccess(row) {
		inBounds := c.arrayIndexInBounds(matrix, arrType.ElemType, index)
		c.recordStmtBoundsCheck(inBounds)
		dimensions[0] = c.builder.CreateSelect(inBounds, dimensions[0], c.ConstI64(0), "array_subarray_dimension")
	}
	return c.viewRow(matrix, index, dimensions)
}

// compileArrayRangeCallArg builds the internal descriptor used only at an
// immediate call boundary. Ordinary array indexing still lowers to the final
// selected element/subarray and therefore cannot expose or retain ArrayRange.
func (c *Compiler) compileArrayRangeCallArg(expr *ast.ArrayRangeExpression, typ ArrayRange) *Symbol {
	arraySym, rangeSym, _ := c.compileArrayRangeOperands(expr)

	_, arrayIsIdent := expr.Array.(*ast.Identifier)
	return &Symbol{
		Val:      c.CreateArrayRange(arraySym.Val, rangeSym.Val, typ),
		Type:     typ,
		Borrowed: arrayIsIdent || arraySym.Borrowed,
	}
}

func (c *Compiler) normalizeArrayIndex(idxSym *Symbol) llvm.Value {
	idxVal := idxSym.Val
	intType, ok := idxSym.Type.(Int)
	if !ok || intType.Width == 64 {
		return idxVal
	}
	if intType.Width == 1 {
		panic("internal: I1 array index should be rejected by type solver")
	}
	return c.builder.CreateIntCast(idxVal, c.Context.Int64Type(), "arr_idx_cast")
}

func (c *Compiler) storeRangedOutput(output *Symbol, value llvm.Value, valueType Type) {
	c.freeSymbolValue(output, "old_output")
	c.storeSymbolToSlot(
		output,
		&Symbol{Val: value, Type: valueType},
		output.Type.(Ptr).Elem,
		"range_output_store",
	)
}

// viewRow returns the row of array at index, with the given dimensions, as a
// view: an array that reads array's own buffer through a header on the stack.
// It owns nothing and must not outlive array.
func (c *Compiler) viewRow(array *Symbol, index llvm.Value, dimensions []llvm.Value) *Symbol {
	arrayType := array.Type.(Array)
	length := c.scaleByDimensions(c.ConstI64(1), dimensions)
	start := c.builder.CreateMul(index, length, "array_subarray_start")
	elements := c.builder.CreateGEP(c.mapToLLVMType(arrayType.ElemType), c.ArrayData(array, arrayType.ElemType), []llvm.Value{start}, "array_subarray_elements")

	// The runtime's array header: length, capacity, elements.
	i64 := c.Context.Int64Type()
	headerType := c.Context.StructType([]llvm.Type{i64, i64, elements.Type()}, false)
	header := c.builder.CreateInsertValue(llvm.ConstNull(headerType), length, 0, "array_subarray_header")
	header = c.builder.CreateInsertValue(header, elements, 2, "array_subarray_header")
	slot := c.createEntryBlockAlloca(headerType, "array_subarray_view")
	c.builder.CreateStore(header, slot)

	view := c.arrayValueSymbol(slot, arrayIndexResultType(arrayType).(Array), dimensions)
	view.Borrowed = true
	return view
}

func (c *Compiler) compileArraySubarray(array *Symbol, index llvm.Value) *Symbol {
	return c.deepCopyIfNeeded(c.viewRow(array, index, c.arrayDimensions(array)[1:]))
}

func (c *Compiler) zeroArraySubarray(array *Symbol) *Symbol {
	arrayType := array.Type.(Array)
	resultType := arrayIndexResultType(arrayType).(Array)
	dimensions := c.arrayDimensions(array)[1:]
	length := dimensions[0]
	for _, dimension := range dimensions[1:] {
		length = c.builder.CreateMul(length, dimension, "array_zero_subarray_len")
	}
	data := c.CreateArrayForType(arrayType.ElemType, length)
	return c.arrayValueSymbol(data, resultType, dimensions)
}

func (c *Compiler) checkedArraySubarray(array *Symbol, index llvm.Value, inBounds llvm.Value) llvm.Value {
	resultType := arrayIndexResultType(array.Type.(Array)).(Array)
	resultSlot := c.createEntryBlockAlloca(c.mapToLLVMType(resultType), "array_subarray_checked_mem")
	getBlock, missBlock, contBlock := c.createIfElseCont(inBounds, "array_subarray_in_bounds", "array_subarray_oob", "array_subarray_cont")

	c.builder.SetInsertPointAtEnd(getBlock)
	subarray := c.compileArraySubarray(array, index)
	c.createStore(subarray.Val, resultSlot, resultType)
	c.builder.CreateBr(contBlock)

	c.builder.SetInsertPointAtEnd(missBlock)
	zero := c.zeroArraySubarray(array)
	c.createStore(zero.Val, resultSlot, resultType)
	c.builder.CreateBr(contBlock)

	c.builder.SetInsertPointAtEnd(contBlock)
	return c.createLoad(resultSlot, resultType, "array_subarray_checked")
}

// compileArrayRangeExpression compiles an array indexing expression. A ranged
// index is always finalized or collected through the surrounding loop; only a
// scalar element/subarray value reaches compileArrayRangeBasic.
func (c *Compiler) compileArrayRangeExpression(expr *ast.ArrayRangeExpression, dest []*ast.Identifier) []*Symbol {
	info := c.ExprCache[key(c.FuncNameMangled, expr)]
	if len(c.pendingLoopRanges(info.Ranges)) > 0 {
		return c.compileArrayRangeRanges(info, dest)
	}
	return c.compileArrayRangeBasic(expr)
}

func (c *Compiler) compileArrayRangeBasic(expr *ast.ArrayRangeExpression) []*Symbol {
	arraySym, idxSym, arrType := c.compileArrayRangeOperands(expr)

	if idxSym.Type.Kind() == RangeKind {
		panic("internal: ranged array access reached scalar lowering without an iterator loop")
	}
	// Scalar element access does not retain the source array pointer.
	// Release temporary array sources on all scalar return paths; a consumed
	// frame mask ((arr > 1)[i]) is recorded so the sweep skips it.
	defer c.freeConsumedTemporary(expr.Array, []*Symbol{arraySym})

	// Scalar index - element access
	arrElemType := arrType.ElemType
	resultType := arrayIndexResultType(arrType)
	idxVal := c.normalizeArrayIndex(idxSym)

	// Bounds are checked in IR before get. OOB reads materialize a zero value
	// for expression evaluation; assignment/condition guards decide whether the
	// enclosing statement commits.
	if c.currentLoopBoundsMode() == loopBoundsModeAffineFast && c.isFastAffineAccess(expr) {
		return []*Symbol{c.arrayElementAt(arraySym, idxVal)}
	}

	inBounds := c.arrayIndexInBounds(arraySym, arrElemType, idxVal)
	c.recordStmtBoundsCheck(inBounds)
	if arrType.Rank > 1 {
		return []*Symbol{{Type: resultType, Val: c.checkedArraySubarray(arraySym, idxVal, inBounds)}}
	}
	elemVal := c.checkedArrayGet(arraySym, arrElemType, resultType, idxVal, inBounds)

	return []*Symbol{{Type: resultType, Val: elemVal}}
}

// arrayElementAt reads the element, or a matrix's row, at idx, which the
// caller has checked is in bounds.
func (c *Compiler) arrayElementAt(array *Symbol, idx llvm.Value) *Symbol {
	arrType := array.Type.(Array)
	if arrType.Rank > 1 {
		return c.compileArraySubarray(array, idx)
	}
	return &Symbol{Type: arrayIndexResultType(arrType), Val: c.ArrayGet(array, arrType.ElemType, idx)}
}

// borrowElementAt reads the element, or a matrix's row, at idx as
// arrayElementAt does, in place: what it returns is array's own.
func (c *Compiler) borrowElementAt(array *Symbol, idx llvm.Value) *Symbol {
	arrType := array.Type.(Array)
	if arrType.Rank > 1 {
		return c.viewRow(array, idx, c.arrayDimensions(array)[1:])
	}
	return &Symbol{Type: arrayIndexResultType(arrType), Val: c.ArrayGetBorrowed(array, arrType.ElemType, idx), Borrowed: true}
}

func (c *Compiler) compileArrayRangeRanges(info *ExprInfo, dest []*ast.Identifier) []*Symbol {
	PushScope(&c.Scopes, BlockScope)
	defer c.popScope()

	outputs := c.makeSeededTempOutputs(dest, info.OutTypes)
	c.bindRangedTempOutputs(dest, outputs)
	output := outputs[0]

	withCollectorPreparedLoopNest(c, info.Rewrite.(*ast.ArrayRangeExpression), info.Ranges, nil, nil, func(rew *ast.ArrayRangeExpression) {
		// A read in an operand records here. The statement's frame is seeded once
		// before the loop, so it would carry a failure into later iterations.
		guardPtr := c.pushBoundsGuard("array_range_iter_bounds_guard")
		defer c.popBoundsGuard()

		c.compileCondOperands(rew, func() {
			arraySym, idxSym, arrType := c.compileArrayRangeOperands(rew)
			// Source operands are temporary for each loop iteration in this path.
			defer c.freeTemporary(rew.Array, []*Symbol{arraySym})
			defer c.freeTemporary(rew.Range, []*Symbol{idxSym})

			if idxSym.Type.Kind() == RangeKind {
				panic("internal: range-lowered array access requires scalar index")
			}

			arrElemType := arrType.ElemType
			resultType := arrayIndexResultType(arrType)
			idxVal := c.normalizeArrayIndex(idxSym)

			if c.currentLoopBoundsMode() == loopBoundsModeAffineFast && c.isFastAffineAccess(rew) {
				if arrType.Rank > 1 {
					subarray := c.compileArraySubarray(arraySym, idxVal)
					c.storeRangedOutput(output, subarray.Val, resultType)
					return
				}
				elemVal := c.ArrayGet(arraySym, arrElemType, idxVal)
				c.storeRangedOutput(output, elemVal, resultType)
				return
			}

			inBounds := c.arrayIndexInBounds(arraySym, arrElemType, idxVal)
			if c.stmtBoundsUsed() {
				operandsOK := c.createLoad(guardPtr, Int{Width: 1}, "array_range_operands_ok")
				inBounds = c.builder.CreateAnd(operandsOK, inBounds, "array_range_iter_ok")
			}
			if c.inArrayLiteralCellMode() {
				storeBlock, missBlock, contBlock := c.createIfElseCont(inBounds, "arr_range_store", "arr_range_zero", "arr_range_cont")

				c.builder.SetInsertPointAtEnd(storeBlock)
				if arrType.Rank > 1 {
					subarray := c.compileArraySubarray(arraySym, idxVal)
					c.storeRangedOutput(output, subarray.Val, resultType)
				} else {
					elemVal := c.ArrayGet(arraySym, arrElemType, idxVal)
					c.storeRangedOutput(output, elemVal, resultType)
				}
				c.builder.CreateBr(contBlock)

				c.builder.SetInsertPointAtEnd(missBlock)
				zeroVal := c.makeZeroValue(resultType)
				if arrType.Rank > 1 {
					zeroVal = c.zeroArraySubarray(arraySym)
				}
				c.storeRangedOutput(output, zeroVal.Val, zeroVal.Type)
				c.builder.CreateBr(contBlock)

				c.builder.SetInsertPointAtEnd(contBlock)
				return
			}

			storeBlock, contBlock := c.createIfCont(inBounds, "arr_range_store", "arr_range_cont")

			c.builder.SetInsertPointAtEnd(storeBlock)
			if arrType.Rank > 1 {
				subarray := c.compileArraySubarray(arraySym, idxVal)
				c.storeRangedOutput(output, subarray.Val, resultType)
			} else {
				elemVal := c.ArrayGet(arraySym, arrElemType, idxVal)
				c.storeRangedOutput(output, elemVal, resultType)
			}
			c.builder.CreateBr(contBlock)

			c.builder.SetInsertPointAtEnd(contBlock)
		})
	})

	return c.loadOutputValues(outputs, "final")
}
