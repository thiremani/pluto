#include "array.h"
#include "util.h"
#include <stdlib.h>
#include <string.h>
#include <stdio.h>
#include <stdarg.h>
#include <limits.h>   /* SIZE_MAX */

#define PT_MAX(a,b) ((a)>(b)?(a):(b))

/* ---------- helpers ---------- */

/* The compiler allocates a view's header by this size (viewRow). */
#define PT_CHECK_HEADER(NAME)                                            \
    _Static_assert(sizeof(struct NAME) == 24, #NAME " is not { i64, i64, ptr }")

/* Overflow-safe capacity growth with explicit OOM reporting. */
#define PT_DEF_ENSURE_CAP(NAME, T, VEC_T)                                \
static int NAME##_ensure_cap(VEC_T* v, size_t add) {                     \
    /* add may be 0; we only grow */                                     \
    size_t n = v->n;                                                     \
    if (add > SIZE_MAX - n) return -1;                                   \
    size_t need = n + add;                                               \
    size_t curm = v->m;                                                  \
    if (need <= curm) return 0;                                          \
    size_t newm = PT_MAX((size_t)2, curm);                               \
    while (newm < need) {                                                \
        if (newm > SIZE_MAX / 2u) { newm = need; break; }                \
        newm <<= 1;                                                      \
    }                                                                    \
    if (sizeof(T) != 0 && newm > SIZE_MAX / sizeof(T)) return -1;        \
    T* a = (T*)realloc(v->a, newm * sizeof(T));                          \
    if (!a && newm) return -1;                                           \
    v->a = a; v->m = newm;                                               \
    return 0;                                                            \
}

/* ========== Numeric vector generator (all types from array_types.def) ========== */

#define PT_DEF_VEC_NUMERIC(SUF, T, NAME)                                 \
typedef struct { size_t n, m; T* a; } SUF##_vec;                         \
struct NAME { SUF##_vec v; };                                            \
PT_CHECK_HEADER(NAME);                                                   \
PT_DEF_ENSURE_CAP(SUF, T, SUF##_vec)                                     \
NAME* arr_##SUF##_new(void){                                             \
    NAME* a = (NAME*)calloc(1, sizeof *a);                               \
    return a;                                                            \
}                                                                        \
void arr_##SUF##_free(NAME* a){                                          \
    if (!a) return;                                                      \
    free(a->v.a);                                                        \
    free(a);                                                             \
}                                                                        \
NAME* arr_##SUF##_copy(const NAME* a){                                   \
    if (!a) return NULL;                                                 \
    NAME* copy = arr_##SUF##_new();                                      \
    if (!copy) return NULL;                                              \
    size_t len = (size_t)a->v.n;                                         \
    if (len > 0) {                                                       \
        if (SUF##_ensure_cap(&copy->v, len) != 0) {                      \
            arr_##SUF##_free(copy);                                      \
            return NULL;                                                 \
        }                                                                \
        for (size_t i = 0; i < len; ++i) {                               \
            copy->v.a[i] = a->v.a[i];                                    \
        }                                                                \
        copy->v.n = len;                                                 \
    }                                                                    \
    return copy;                                                         \
}                                                                        \
void arr_##SUF##_view(NAME* view, const NAME* a,                         \
                      size_t start, size_t n){                           \
    *view = (NAME){{ n, 0, n ? a->v.a + start : NULL }};                 \
}                                                                        \
size_t arr_##SUF##_len(const NAME* a){ return a ? (size_t)a->v.n : 0; }  \
size_t arr_##SUF##_cap(const NAME* a){ return a ? (size_t)a->v.m : 0; }  \
int arr_##SUF##_reserve(NAME* a, size_t cap){                            \
    if (!a) return -1;                                                   \
    if (cap <= (size_t)a->v.m) return 0;                                 \
    size_t n = (size_t)a->v.n;                                           \
    return SUF##_ensure_cap(&a->v, cap > n ? (cap - n) : 0);             \
}                                                                        \
int arr_##SUF##_resize(NAME* a, size_t new_len, T fill){                 \
    if (!a) return -1;                                                   \
    size_t n = (size_t)a->v.n;                                           \
    if (new_len <= n) { a->v.n = new_len; return 0; }                    \
    size_t add = new_len - n;                                            \
    if (SUF##_ensure_cap(&a->v, add) != 0) return -1;                    \
    for (size_t i = 0; i < add; ++i) a->v.a[n + i] = fill;               \
    a->v.n = new_len;                                                    \
    return 0;                                                            \
}                                                                        \
int arr_##SUF##_push(NAME* a, T v){                                      \
    if (!a) return -1;                                                   \
    if (SUF##_ensure_cap(&a->v, 1) != 0) return -1;                      \
    a->v.a[a->v.n++] = v;                                                \
    return 0;                                                            \
}                                                                        \
int arr_##SUF##_pop(NAME* a, T* out){                                    \
    if (!a || a->v.n == 0) return -1;                                    \
    T v = a->v.a[--a->v.n];                                              \
    if (out) *out = v;                                                   \
    return 0;                                                            \
}                                                                        \
T arr_##SUF##_get(const NAME* a, size_t i){ return a->v.a[i]; }          \
void arr_##SUF##_set(NAME* a, size_t i, T v){ a->v.a[i] = v; }                                                                        \
void arr_##SUF##_swap(NAME* a, size_t i, size_t j){                      \
    if (!a) return;                                                      \
    T t = a->v.a[i]; a->v.a[i] = a->v.a[j]; a->v.a[j] = t;               \
}                                                                        \
T* arr_##SUF##_data(NAME* a){ return a ? a->v.a : NULL; }

/* Instantiate all numeric vectors */
#define PT_XNUM(SUF, T, NAME) PT_DEF_VEC_NUMERIC(SUF, T, NAME)
#include "array_types.def"
#undef PT_XNUM

/* ========== String vector (owning char*) — bespoke ========== */

typedef struct { size_t n, m; char** a; } PtStrVec;
struct PtArrayStr { PtStrVec v; };
PT_CHECK_HEADER(PtArrayStr);
PT_DEF_ENSURE_CAP(str, char*, PtStrVec)

static void pt_str_free_range(PtArrayStr* a, size_t begin, size_t end){
    /* frees [begin, end) */
    if (!a) return;
    size_t n = (size_t)a->v.n;
    if (begin > end || end > n) return;
    for (size_t i = begin; i < end; ++i) free(a->v.a[i]);
}

PtArrayStr* arr_str_new(void){
    PtArrayStr* a = (PtArrayStr*)calloc(1, sizeof *a);
    return a;
}

void arr_str_free(PtArrayStr* a){
    if (!a) return;
    pt_str_free_range(a, 0, (size_t)a->v.n);
    free(a->v.a);
    free(a);
}

PtArrayStr* arr_str_copy(const PtArrayStr* a){
    if (!a) return NULL;
    PtArrayStr* copy = arr_str_new();
    if (!copy) return NULL;
    size_t len = (size_t)a->v.n;
    if (len > 0) {
        if (str_ensure_cap(&copy->v, len) != 0) {
            arr_str_free(copy);
            return NULL;
        }
        /* Deep copy each string */
        for (size_t i = 0; i < len; ++i) {
            char* dup = dup_cstr(a->v.a[i]);
            if (!dup) {
                /* Cleanup on failure */
                pt_str_free_range(copy, 0, i);
                arr_str_free(copy);
                return NULL;
            }
            copy->v.a[i] = dup;
        }
        copy->v.n = len;
    }
    return copy;
}

void arr_str_view(PtArrayStr* view, const PtArrayStr* a, size_t start, size_t n){
    *view = (PtArrayStr){{ n, 0, n ? a->v.a + start : NULL }};
}

size_t arr_str_len(const PtArrayStr* a){ return a ? (size_t)a->v.n : 0; }
size_t arr_str_cap(const PtArrayStr* a){ return a ? (size_t)a->v.m : 0; }

int arr_str_reserve(PtArrayStr* a, size_t cap){
    if (!a) return -1;
    if (cap <= (size_t)a->v.m) return 0;
    size_t n = (size_t)a->v.n;
    return str_ensure_cap(&a->v, cap > n ? (cap - n) : 0);
}

int arr_str_resize(PtArrayStr* a, size_t new_len){
    if (!a) return -1;
    size_t n = (size_t)a->v.n;
    if (new_len <= n) {
        pt_str_free_range(a, new_len, n);
        a->v.n = new_len;
        return 0;
    }
    size_t add = new_len - n;
    if (str_ensure_cap(&a->v, add) != 0) return -1;

    /* allocate first, then commit; rollback cleanly on OOM */
    size_t i = 0;
    for (; i < add; ++i) {
        char* dup = dup_cstr("");
        if (!dup) break;
        a->v.a[n + i] = dup;
    }
    if (i != add) {
        pt_str_free_range(a, n, n + i);
        return -1;
    }
    a->v.n = new_len;
    return 0;
}

int arr_str_push(PtArrayStr* a, const char* s){
    if (!a) return -1;
    if (str_ensure_cap(&a->v, 1) != 0) return -1;
    char* dup = dup_cstr(s);
    if (!dup) return -1;
    a->v.a[a->v.n++] = dup;
    return 0;
}

int arr_str_push_own(PtArrayStr* a, char* s){
    if (!a || !s) return -1;
    if (str_ensure_cap(&a->v, 1) != 0) return -1;
    a->v.a[a->v.n++] = s;  // takes ownership; caller must not free s
    return 0;
}

int arr_str_pop(PtArrayStr* a, char** out){
    if (!a || a->v.n == 0) return -1;
    char* v = a->v.a[--a->v.n];
    if (out) *out = v;   /* caller owns; do not free here */
    return 0;
}

char* arr_str_get(const PtArrayStr* a, size_t i){
    if (!a || i >= (size_t)a->v.n) return NULL;
    return dup_cstr(a->v.a[i]);  // caller owns the copy
}

const char* arr_str_borrow(const PtArrayStr* a, size_t i){
    if (!a || i >= (size_t)a->v.n) return NULL;
    return a->v.a[i];  // borrowed pointer; caller must NOT free
}

int arr_str_set(PtArrayStr* a, size_t i, const char* s){
    char* dup = dup_cstr(s);
    if (!dup) return -1;
    free(a->v.a[i]);
    a->v.a[i] = dup;
    return 0;
}

void arr_str_set_own(PtArrayStr* a, size_t i, char* s){
    if (a->v.a[i] == s) return;  // no-op for self-assignment
    free(a->v.a[i]);
    a->v.a[i] = s;  // takes ownership; caller must not free s
}

void arr_str_swap(PtArrayStr* a, size_t i, size_t j){
    if (!a) return;
    char* t = a->v.a[i]; a->v.a[i] = a->v.a[j]; a->v.a[j] = t;
}

const char* const* arr_str_data(const PtArrayStr* a){
    return a ? (const char* const*)a->v.a : NULL;
}

/* -------- Stringification helpers (malloc'ed char*) -------- */

typedef struct {
    char* data;
    size_t len;
    size_t cap;
} StrBuf;

static int strbuf_printf(StrBuf* sb, const char* fmt, ...) {
    va_list args, args_copy;
    va_start(args, fmt);
    va_copy(args_copy, args);
    
    size_t avail = sb->cap - sb->len;
    int needed = vsnprintf(sb->data + sb->len, avail, fmt, args);
    if (needed < 0) {
        va_end(args);
        va_end(args_copy);
        return -1;
    }
    
    if ((size_t)needed >= avail) {
        // Grow buffer
        size_t new_cap = sb->cap * 2;
        while (new_cap < sb->len + (size_t)needed + 1) new_cap *= 2;
        char* new_data = realloc(sb->data, new_cap);
        if (!new_data) { va_end(args); va_end(args_copy); return -1; }
        sb->data = new_data;
        sb->cap = new_cap;
        
        // Retry
        int needed2 = vsnprintf(sb->data + sb->len, sb->cap - sb->len, fmt, args_copy);
        if (needed2 < 0) { va_end(args); va_end(args_copy); return -1; }
        needed = needed2;
    }

    sb->len += needed;
    va_end(args);
    va_end(args_copy);
    return 0;
}

#define PT_STRBUF_FORMAT_VALUE(SB, FMT, COUNT, FIRST, SECOND, VALUE) \
    ((COUNT) == 0 ? strbuf_printf((SB), (FMT), (VALUE)) :            \
     (COUNT) == 1 ? strbuf_printf((SB), (FMT), (FIRST), (VALUE)) :   \
     (COUNT) == 2 ? strbuf_printf((SB), (FMT), (FIRST), (SECOND), (VALUE)) : -1)

static int strbuf_format_i64(StrBuf* sb, const char* fmt, const char* escaped_nul_fmt,
                             char conversion, int dynamic_arg_count, int first_arg,
                             int second_arg, int64_t value) {
    if (conversion == 'c') {
        unsigned char char_value = (unsigned char)value;
        if (char_value != '\0') {
            return PT_STRBUF_FORMAT_VALUE(sb, fmt, dynamic_arg_count, first_arg, second_arg,
                                         (int)char_value);
        }
        return PT_STRBUF_FORMAT_VALUE(sb, escaped_nul_fmt, dynamic_arg_count,
                                      first_arg, second_arg, "\\x00");
    }
    if (conversion == 'u' || conversion == 'o' || conversion == 'x' || conversion == 'X') {
        return PT_STRBUF_FORMAT_VALUE(sb, fmt, dynamic_arg_count, first_arg, second_arg,
                                     (unsigned long long)value);
    }
    return PT_STRBUF_FORMAT_VALUE(sb, fmt, dynamic_arg_count, first_arg, second_arg,
                                 (long long)value);
}

static int strbuf_format_f64(StrBuf* sb, const char* fmt, int dynamic_arg_count,
                             int first_arg, int second_arg, double value) {
    return PT_STRBUF_FORMAT_VALUE(sb, fmt, dynamic_arg_count, first_arg, second_arg, value);
}

static int strbuf_format_str(StrBuf* sb, const char* fmt, int dynamic_arg_count,
                             int first_arg, int second_arg, const char* value) {
    return PT_STRBUF_FORMAT_VALUE(sb, fmt, dynamic_arg_count, first_arg, second_arg,
                                 value ? value : "");
}

/* A specifier formats the cells of one element kind. A cell of any other
 * kind, as the other columns of a table have, prints its default. */
typedef struct {
    const char* fmt;
    char* nul_fmt; /* fmt ending in %s, for the NUL byte that %c cannot print */
    char conversion;
    int32_t kind;
    int dynamic_arg_count;
    int first_arg;
    int second_arg;
} CellFormat;

static int cell_format_init(CellFormat* format, const char* fmt, int32_t kind,
                            int dynamic_arg_count, int first_arg, int second_arg) {
    size_t fmt_len = strlen(fmt);
    *format = (CellFormat){fmt, NULL, fmt[fmt_len - 1], kind,
                           dynamic_arg_count, first_arg, second_arg};
    if (format->conversion != 'c') return 0;

    format->nul_fmt = dup_cstr(fmt);
    if (!format->nul_fmt) return -1;
    format->nul_fmt[fmt_len - 1] = 's';
    return 0;
}

static int strbuf_format_cell(StrBuf* sb, const void* values, size_t index,
                              const CellFormat* format) {
    switch (format->kind) {
    case PT_ELEM_I64:
        return strbuf_format_i64(sb, format->fmt, format->nul_fmt, format->conversion,
                                 format->dynamic_arg_count, format->first_arg,
                                 format->second_arg,
                                 arr_i64_get((const PtArrayI64*)values, index));
    case PT_ELEM_F64:
        return strbuf_format_f64(sb, format->fmt, format->dynamic_arg_count,
                                 format->first_arg, format->second_arg,
                                 arr_f64_get((const PtArrayF64*)values, index));
    case PT_ELEM_STR:
        return strbuf_format_str(sb, format->fmt, format->dynamic_arg_count,
                                 format->first_arg, format->second_arg,
                                 arr_str_borrow((const PtArrayStr*)values, index));
    default:
        return -1;
    }
}

/* format is NULL when the value prints without a specifier. */
static int strbuf_array_cell(StrBuf* sb, const void* values, int32_t kind, size_t index,
                             const CellFormat* format) {
    if (format && format->kind == kind) return strbuf_format_cell(sb, values, index, format);

    switch (kind) {
    case PT_ELEM_I64:
        return strbuf_printf(sb, "%lld", (long long)arr_i64_get((const PtArrayI64*)values, index));
    case PT_ELEM_F64: {
        double value = arr_f64_get((const PtArrayF64*)values, index);
        const char* special = f64_special_str(value);
        /* %g's 6 significant digits keep arrays short; f64_str prints up to 15. */
        return special ? strbuf_printf(sb, "%s", special) : strbuf_printf(sb, "%g", value);
    }
    case PT_ELEM_STR: {
        char* quoted = str_quote(arr_str_borrow((const PtArrayStr*)values, index));
        if (!quoted) return -1;
        int result = strbuf_printf(sb, "%s", quoted);
        free(quoted);
        return result;
    }
    default:
        return -1;
    }
}

static int strbuf_indent(StrBuf* sb, size_t depth) {
    if (strbuf_printf(sb, "\n") < 0) return -1;
    for (size_t i = 0; i < depth; ++i) {
        if (strbuf_printf(sb, "    ") < 0) return -1;
    }
    return 0;
}

static int strbuf_array_nd(StrBuf* sb, const void* values, int32_t kind, size_t rank,
                           const size_t* dimensions, size_t depth, size_t* value_index,
                           const CellFormat* format) {
    if (strbuf_printf(sb, "[") < 0) return -1;

    if (rank == 1) {
        for (size_t i = 0; i < dimensions[0]; ++i) {
            if (i > 0 && strbuf_printf(sb, " ") < 0) return -1;
            if (strbuf_array_cell(sb, values, kind, (*value_index)++, format) < 0) return -1;
        }
    } else if (rank == 2 && dimensions[0] > 0 && dimensions[1] == 0) {
        /* Empty rows need explicit child arrays because blank block rows carry no shape. */
        for (size_t row = 0; row < dimensions[0]; ++row) {
            if (row > 0 && strbuf_printf(sb, " ") < 0) return -1;
            if (strbuf_printf(sb, "[]") < 0) return -1;
        }
    } else {
        /* Block layout consumes two dimensions; each cell prints the remaining rank. */
        for (size_t row = 0; row < dimensions[0]; ++row) {
            if (strbuf_indent(sb, depth + 1) < 0) return -1;
            for (size_t col = 0; col < dimensions[1]; ++col) {
                if (col > 0 && strbuf_printf(sb, " ") < 0) return -1;
                if (rank == 2) {
                    if (strbuf_array_cell(sb, values, kind, (*value_index)++, format) < 0) return -1;
                } else if (strbuf_array_nd(sb, values, kind, rank - 2, dimensions + 2,
                                           depth + 1, value_index, format) < 0) {
                    return -1;
                }
            }
        }
        if (strbuf_indent(sb, depth) < 0) return -1;
    }

    return strbuf_printf(sb, "]");
}

static const char* array_nd_text(const void* values, int32_t kind, size_t rank,
                                 const size_t* dimensions, const CellFormat* format) {
    StrBuf sb = {malloc(256), 0, 256};
    if (!sb.data) return NULL;

    if (rank == 0 || !dimensions) goto fail;
    size_t value_index = 0;
    if (strbuf_array_nd(&sb, values, kind, rank, dimensions, 0, &value_index, format) < 0) goto fail;
    return sb.data;

fail:
    free(sb.data);
    return NULL;
}

const char* array_nd_str(const void* values, int32_t kind, size_t rank,
                         const size_t* dimensions) {
    return array_nd_text(values, kind, rank, dimensions, NULL);
}

const char* array_nd_format(const void* values, int32_t kind, size_t rank,
                            const size_t* dimensions, const char* fmt,
                            int dynamic_arg_count, int first_arg, int second_arg) {
    CellFormat format;
    if (cell_format_init(&format, fmt, kind, dynamic_arg_count, first_arg, second_arg) < 0) {
        return NULL;
    }

    const char* text = array_nd_text(values, kind, rank, dimensions, &format);
    free(format.nul_fmt);
    return text;
}

/* Aborts the process; called from generated code when a runtime shape check
 * fails while stacking or concatenating arrays. Static shape mismatches are
 * compile errors instead. */
void array_shape_fail(size_t expected, size_t got) {
    fflush(stdout);
    fprintf(stderr, "pluto: array shape mismatch: expected dimension %zu, got %zu\n",
            expected, got);
    fflush(stderr);
    abort();
}

/* Aborts the process; called from generated code when concatenating arrays
 * would overflow an outer dimension. Only zero-width rows can get this far,
 * since they use no memory. */
void array_dim_overflow(size_t left, size_t right) {
    fflush(stdout);
    fprintf(stderr, "pluto: array dimension overflow: %zu + %zu\n", left, right);
    fflush(stderr);
    abort();
}

static const char* table_text(size_t rows, size_t cols, const char* const* names,
                              const int32_t* kinds, const void* const* columns,
                              const CellFormat* format) {
    StrBuf sb = {malloc(256), 0, 256};
    if (!sb.data) return NULL;

    int has_headers = 0;
    for (size_t col = 0; col < cols; ++col) {
        if (names[col][0] != '\0') {
            has_headers = 1;
            break;
        }
    }

    if (strbuf_printf(&sb, "[") < 0) goto fail;
    if (has_headers) {
        if (strbuf_printf(&sb, "\n  : ") < 0) goto fail;
        for (size_t col = 0; col < cols; ++col) {
            if (col > 0 && strbuf_printf(&sb, " ") < 0) goto fail;
            if (strbuf_printf(&sb, "%s", names[col]) < 0) goto fail;
        }
    }
    for (size_t row = 0; row < rows; ++row) {
        if (strbuf_printf(&sb, "\n    ") < 0) goto fail;
        for (size_t col = 0; col < cols; ++col) {
            if (col > 0 && strbuf_printf(&sb, " ") < 0) goto fail;
            if (strbuf_array_cell(&sb, columns[col], kinds[col], row, format) < 0) goto fail;
        }
    }
    if ((has_headers || rows > 0) && strbuf_printf(&sb, "\n") < 0) goto fail;
    if (strbuf_printf(&sb, "]") < 0) goto fail;
    return sb.data;

fail:
    free(sb.data);
    return NULL;
}

const char* table_str(size_t rows, size_t cols, const char* const* names,
                      const int32_t* kinds, const void* const* columns) {
    return table_text(rows, cols, names, kinds, columns, NULL);
}

const char* table_format(size_t rows, size_t cols, const char* const* names,
                         const int32_t* kinds, const void* const* columns,
                         int32_t format_kind, const char* fmt,
                         int dynamic_arg_count, int first_arg, int second_arg) {
    CellFormat format;
    if (cell_format_init(&format, fmt, format_kind, dynamic_arg_count, first_arg, second_arg) < 0) {
        return NULL;
    }

    const char* text = table_text(rows, cols, names, kinds, columns, &format);
    free(format.nul_fmt);
    return text;
}

const char* arr_i64_str(const PtArrayI64* a) {
    size_t length = arr_i64_len(a);
    return array_nd_str(a, PT_ELEM_I64, 1, &length);
}

const char* arr_f64_str(const PtArrayF64* a) {
    size_t length = arr_f64_len(a);
    return array_nd_str(a, PT_ELEM_F64, 1, &length);
}

const char* arr_str_str(const PtArrayStr* a) {
    size_t length = arr_str_len(a);
    return array_nd_str(a, PT_ELEM_STR, 1, &length);
}

const char* arr_i64_format(const PtArrayI64* a, const char* fmt,
                           int dynamic_arg_count, int first_arg, int second_arg) {
    size_t length = arr_i64_len(a);
    return array_nd_format(a, PT_ELEM_I64, 1, &length, fmt, dynamic_arg_count, first_arg, second_arg);
}

const char* arr_f64_format(const PtArrayF64* a, const char* fmt,
                           int dynamic_arg_count, int first_arg, int second_arg) {
    size_t length = arr_f64_len(a);
    return array_nd_format(a, PT_ELEM_F64, 1, &length, fmt, dynamic_arg_count, first_arg, second_arg);
}

const char* arr_str_format(const PtArrayStr* a, const char* fmt,
                           int dynamic_arg_count, int first_arg, int second_arg) {
    size_t length = arr_str_len(a);
    return array_nd_format(a, PT_ELEM_STR, 1, &length, fmt, dynamic_arg_count, first_arg, second_arg);
}

#undef PT_STRBUF_FORMAT_VALUE
