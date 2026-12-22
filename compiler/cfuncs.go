package compiler

import "tinygo.org/x/go-llvm"

const (
	// System functions
	PRINTF        = "printf"
	SPRINTF_ALLOC = "sprintf_alloc"
	FREE          = "free"
	STRDUP        = "strdup"

	// Range functions
	RANGE_I64_STR = "range_i64_str"

	// Scalar string functions
	F64_STR          = "f64_str"
	F32_STR          = "f32_str"
	STR_QUOTE        = "str_quote"
	STR_QUOTE_PREFIX = "str_quote_prefix"
	STR_HEX          = "str_hex"
	ARRAY_ND_STR     = "array_nd_str"
	ARRAY_ND_FORMAT  = "array_nd_format"
	ARRAY_SHAPE_FAIL = "array_shape_fail"
	TABLE_STR        = "table_str"
	TABLE_FORMAT     = "table_format"

	ARRAY_DIM_OVERFLOW = "array_dim_overflow"
	DIV_ZERO_FAIL      = "div_zero_fail"

	// Array I64 functions
	ARR_I64_NEW    = "arr_i64_new"
	ARR_I64_RESIZE = "arr_i64_resize"
	ARR_I64_SET    = "arr_i64_set"
	ARR_I64_GET    = "arr_i64_get"
	ARR_I64_LEN    = "arr_i64_len"
	ARR_I64_DATA   = "arr_i64_data"
	ARR_I64_STR    = "arr_i64_str"
	ARR_I64_FORMAT = "arr_i64_format"
	ARR_I64_PUSH   = "arr_i64_push"
	ARR_I64_FREE   = "arr_i64_free"
	ARR_I64_COPY   = "arr_i64_copy"
	ARR_I64_VIEW   = "arr_i64_view"

	// Array F64 functions
	ARR_F64_NEW    = "arr_f64_new"
	ARR_F64_RESIZE = "arr_f64_resize"
	ARR_F64_SET    = "arr_f64_set"
	ARR_F64_GET    = "arr_f64_get"
	ARR_F64_LEN    = "arr_f64_len"
	ARR_F64_DATA   = "arr_f64_data"
	ARR_F64_STR    = "arr_f64_str"
	ARR_F64_FORMAT = "arr_f64_format"
	ARR_F64_PUSH   = "arr_f64_push"
	ARR_F64_FREE   = "arr_f64_free"
	ARR_F64_COPY   = "arr_f64_copy"
	ARR_F64_VIEW   = "arr_f64_view"

	// Array STR functions
	ARR_STR_NEW      = "arr_str_new"
	ARR_STR_RESIZE   = "arr_str_resize"
	ARR_STR_SET      = "arr_str_set"
	ARR_STR_SET_OWN  = "arr_str_set_own"
	ARR_STR_GET      = "arr_str_get"
	ARR_STR_BORROW   = "arr_str_borrow"
	ARR_STR_LEN      = "arr_str_len"
	ARR_STR_DATA     = "arr_str_data"
	ARR_STR_STR      = "arr_str_str"
	ARR_STR_FORMAT   = "arr_str_format"
	ARR_STR_PUSH     = "arr_str_push"
	ARR_STR_PUSH_OWN = "arr_str_push_own"
	ARR_STR_FREE     = "arr_str_free"
	ARR_STR_COPY     = "arr_str_copy"
	ARR_STR_VIEW     = "arr_str_view"
)

// GetFnType returns the LLVM FunctionType for a Pluto runtime helper
// name, like "printf", "free", or "array_nd_str".
func (c *Compiler) GetFnType(name string) llvm.Type {
	// Short helpers to reduce duplication
	charPtr := llvm.PointerType(c.Context.Int8Type(), 0)
	i32 := c.Context.Int32Type()
	i64 := c.Context.Int64Type()
	f64 := c.Context.DoubleType()

	switch name {
	// System functions
	case PRINTF:
		return llvm.FunctionType(c.Context.Int32Type(), []llvm.Type{charPtr}, true)
	case SPRINTF_ALLOC:
		return llvm.FunctionType(charPtr, []llvm.Type{charPtr}, true)
	case FREE:
		return llvm.FunctionType(c.Context.VoidType(), []llvm.Type{charPtr}, false)
	case STRDUP:
		return llvm.FunctionType(charPtr, []llvm.Type{charPtr}, false)

	// Range functions
	case RANGE_I64_STR:
		return llvm.FunctionType(charPtr, []llvm.Type{i64, i64, i64}, false)

	// Scalar string functions
	case F64_STR:
		return llvm.FunctionType(charPtr, []llvm.Type{f64}, false)
	case F32_STR:
		return llvm.FunctionType(charPtr, []llvm.Type{c.Context.FloatType()}, false)
	case STR_QUOTE:
		return llvm.FunctionType(charPtr, []llvm.Type{charPtr}, false)
	case STR_QUOTE_PREFIX:
		return llvm.FunctionType(charPtr, []llvm.Type{charPtr, i64}, false)
	case STR_HEX:
		return llvm.FunctionType(charPtr, []llvm.Type{charPtr, i64, c.Context.Int32Type(), c.Context.Int32Type(), c.Context.Int32Type()}, false)
	case ARRAY_ND_STR:
		return llvm.FunctionType(charPtr, []llvm.Type{charPtr, i32, i64, llvm.PointerType(i64, 0)}, false)
	case ARRAY_ND_FORMAT:
		return llvm.FunctionType(charPtr, []llvm.Type{charPtr, i32, i64, llvm.PointerType(i64, 0), charPtr, i32, i32, i32}, false)
	case ARRAY_SHAPE_FAIL, ARRAY_DIM_OVERFLOW:
		return llvm.FunctionType(c.Context.VoidType(), []llvm.Type{i64, i64}, false)
	case DIV_ZERO_FAIL:
		return llvm.FunctionType(c.Context.VoidType(), nil, false)
	case TABLE_STR:
		return llvm.FunctionType(charPtr, []llvm.Type{i64, i64, charPtr, charPtr, charPtr}, false)
	case TABLE_FORMAT:
		return llvm.FunctionType(charPtr, []llvm.Type{i64, i64, charPtr, charPtr, charPtr, i32, charPtr, i32, i32, i32}, false)

	// A view reads another array's elements in place, whatever their type.
	case ARR_I64_VIEW, ARR_F64_VIEW, ARR_STR_VIEW:
		return llvm.FunctionType(c.Context.VoidType(), []llvm.Type{charPtr, charPtr, i64, i64}, false)

	// Array I64 functions
	case ARR_I64_NEW:
		return llvm.FunctionType(c.NamedOpaquePtr("PtArrayI64"), nil, false)
	case ARR_I64_RESIZE:
		return llvm.FunctionType(c.Context.Int32Type(), []llvm.Type{c.NamedOpaquePtr("PtArrayI64"), i64, i64}, false)
	case ARR_I64_SET:
		return llvm.FunctionType(c.Context.VoidType(), []llvm.Type{c.NamedOpaquePtr("PtArrayI64"), i64, i64}, false)
	case ARR_I64_GET:
		return llvm.FunctionType(i64, []llvm.Type{c.NamedOpaquePtr("PtArrayI64"), i64}, false)
	case ARR_I64_LEN:
		return llvm.FunctionType(i64, []llvm.Type{c.NamedOpaquePtr("PtArrayI64")}, false)
	case ARR_I64_DATA:
		return llvm.FunctionType(llvm.PointerType(i64, 0), []llvm.Type{c.NamedOpaquePtr("PtArrayI64")}, false)
	case ARR_I64_STR:
		return llvm.FunctionType(charPtr, []llvm.Type{c.NamedOpaquePtr("PtArrayI64")}, false)
	case ARR_I64_FORMAT:
		return llvm.FunctionType(charPtr, []llvm.Type{c.NamedOpaquePtr("PtArrayI64"), charPtr, i32, i32, i32}, false)
	case ARR_I64_PUSH:
		pt := c.NamedOpaquePtr("PtArrayI64")
		return llvm.FunctionType(c.Context.Int32Type(), []llvm.Type{pt, i64}, false)
	case ARR_I64_FREE:
		return llvm.FunctionType(c.Context.VoidType(), []llvm.Type{c.NamedOpaquePtr("PtArrayI64")}, false)
	case ARR_I64_COPY:
		pt := c.NamedOpaquePtr("PtArrayI64")
		return llvm.FunctionType(pt, []llvm.Type{pt}, false)

	// Array F64 functions
	case ARR_F64_NEW:
		return llvm.FunctionType(c.NamedOpaquePtr("PtArrayF64"), nil, false)
	case ARR_F64_RESIZE:
		return llvm.FunctionType(c.Context.Int32Type(), []llvm.Type{c.NamedOpaquePtr("PtArrayF64"), i64, f64}, false)
	case ARR_F64_SET:
		return llvm.FunctionType(c.Context.VoidType(), []llvm.Type{c.NamedOpaquePtr("PtArrayF64"), i64, f64}, false)
	case ARR_F64_GET:
		return llvm.FunctionType(f64, []llvm.Type{c.NamedOpaquePtr("PtArrayF64"), i64}, false)
	case ARR_F64_LEN:
		return llvm.FunctionType(i64, []llvm.Type{c.NamedOpaquePtr("PtArrayF64")}, false)
	case ARR_F64_DATA:
		return llvm.FunctionType(llvm.PointerType(f64, 0), []llvm.Type{c.NamedOpaquePtr("PtArrayF64")}, false)
	case ARR_F64_STR:
		return llvm.FunctionType(charPtr, []llvm.Type{c.NamedOpaquePtr("PtArrayF64")}, false)
	case ARR_F64_FORMAT:
		return llvm.FunctionType(charPtr, []llvm.Type{c.NamedOpaquePtr("PtArrayF64"), charPtr, i32, i32, i32}, false)
	case ARR_F64_PUSH:
		pt := c.NamedOpaquePtr("PtArrayF64")
		return llvm.FunctionType(c.Context.Int32Type(), []llvm.Type{pt, f64}, false)
	case ARR_F64_FREE:
		return llvm.FunctionType(c.Context.VoidType(), []llvm.Type{c.NamedOpaquePtr("PtArrayF64")}, false)
	case ARR_F64_COPY:
		pt := c.NamedOpaquePtr("PtArrayF64")
		return llvm.FunctionType(pt, []llvm.Type{pt}, false)

	// Array STR functions
	case ARR_STR_NEW:
		return llvm.FunctionType(c.NamedOpaquePtr("PtArrayStr"), nil, false)
	case ARR_STR_RESIZE:
		return llvm.FunctionType(c.Context.Int32Type(), []llvm.Type{c.NamedOpaquePtr("PtArrayStr"), i64}, false)
	case ARR_STR_SET:
		return llvm.FunctionType(c.Context.Int32Type(), []llvm.Type{c.NamedOpaquePtr("PtArrayStr"), i64, charPtr}, false)
	case ARR_STR_SET_OWN:
		return llvm.FunctionType(c.Context.VoidType(), []llvm.Type{c.NamedOpaquePtr("PtArrayStr"), i64, charPtr}, false)
	case ARR_STR_GET, ARR_STR_BORROW:
		return llvm.FunctionType(charPtr, []llvm.Type{c.NamedOpaquePtr("PtArrayStr"), i64}, false)
	case ARR_STR_LEN:
		return llvm.FunctionType(i64, []llvm.Type{c.NamedOpaquePtr("PtArrayStr")}, false)
	case ARR_STR_DATA:
		return llvm.FunctionType(llvm.PointerType(charPtr, 0), []llvm.Type{c.NamedOpaquePtr("PtArrayStr")}, false)
	case ARR_STR_STR:
		return llvm.FunctionType(charPtr, []llvm.Type{c.NamedOpaquePtr("PtArrayStr")}, false)
	case ARR_STR_FORMAT:
		return llvm.FunctionType(charPtr, []llvm.Type{c.NamedOpaquePtr("PtArrayStr"), charPtr, i32, i32, i32}, false)
	case ARR_STR_PUSH, ARR_STR_PUSH_OWN:
		pt := c.NamedOpaquePtr("PtArrayStr")
		return llvm.FunctionType(c.Context.Int32Type(), []llvm.Type{pt, charPtr}, false)
	case ARR_STR_FREE:
		return llvm.FunctionType(c.Context.VoidType(), []llvm.Type{c.NamedOpaquePtr("PtArrayStr")}, false)
	case ARR_STR_COPY:
		pt := c.NamedOpaquePtr("PtArrayStr")
		return llvm.FunctionType(pt, []llvm.Type{pt}, false)

	default:
		panic("Unknown function name")
	}
}

func (c *Compiler) GetCFunc(name string) (llvm.Type, llvm.Value) {
	fnType := c.GetFnType(name)
	fn := c.Module.NamedFunction(name)
	if fn.IsNil() {
		fn = llvm.AddFunction(c.Module, name, fnType)
	}

	return fnType, fn
}

// NamedOpaquePtr returns a pointer type to a named opaque struct, creating it if needed.
func (c *Compiler) NamedOpaquePtr(name string) llvm.Type {
	st := c.Module.GetTypeByName(name)
	if st.IsNil() {
		st = c.Context.StructCreateNamed(name)
	}
	return llvm.PointerType(st, 0)
}
