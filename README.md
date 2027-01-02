# The Pluto Programming Language

*Taking programming to another planet 🚀*

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/pluto-transparent-dark.png" />
    <source media="(prefers-color-scheme: light)" srcset="assets/pluto-transparent-light.png" />
    <img src="assets/pluto-transparent-light.png" alt="Pluto language logo" width="460" />
  </picture>
</p>

Pluto is a compiled language that combines the clarity of scripting languages with the type-safety, performance, and determinism of systems languages.

Functions in Pluto are **templates** defined in `.pt` files. Call a template with different argument types and Pluto generates specialized native code for each — no generics syntax, no runtime dispatch. Write concise programs that compile into efficient, fully specialized executables.

## Philosophy

- 💎 Purity by design — functions have read-only inputs and writable outputs; structs contain raw data with no hidden pointers
- ✨ The simplicity of scripting
- ⚡ The type safety and speed of low-level languages
- 🧠 Deterministic memory
- 🔧 Automatic specialization
- 🔒 Predictable concurrency

Intended for performance-sensitive scripting, numerical work, simulation, and systems tools.

---

**Design highlights:**

**Purity:** Functions have read-only inputs and writable outputs; structs are raw data with no hidden pointers.

Range-driven auto-vectorization and safe arrays.

Scope-based memory (no nulls, no out-of-bounds, no GC), and concurrency by construction.

---

## Highlights

- Go front-end, LLVM back-end; emits native binaries
- Template functions in `.pt`: specialized per argument types (generics by use)
- Range literals with auto-vectorized execution
- First-class rectangular arrays of any rank (temporarily capped at rank 64 — see Arrays), columnar tables, and link semantics
- Scope-based memory: no nulls, no out-of-bounds, no garbage collector
- printf-style formatting; arrays printable and range streams iterable
- Cross-platform (Linux/macOS/Windows)

## Command name

Release artifacts ship both command names:

- `pluto`
- `plt` (conflict-safe alias)

If `pluto` conflicts on your system, use `plt`.

---

## Quick example

Hello world (`tests/helloworld.spt`):

```python
"hello world"
x = "hello 🙏"
x, "👍"
```

No `main()`, no `print()`, no imports. Values on a line get printed.

Compile and run:

```sh
./pluto tests/helloworld.spt
./tests/helloworld
```

Output:

```text
hello world
hello 🙏 👍
```

Pluto can compile a single `.spt` file or an entire directory — each `.spt` produces a native executable.

---

## How Pluto programs are structured

Pluto separates reusable templates from executable scripts:

| Extension | Purpose                                                                      |
|-----------|------------------------------------------------------------------------------|
| `.pt`     | Template files — functions, operators, structs, constants (act as libraries) |
| `.spt`    | Script files — executable programs that compile to native binaries           |

Source files are UTF-8. Line endings may be LF, CRLF, or CR; each counts as
exactly one line terminator (following Unicode's newline guidelines), so a
file means the same thing on every platform. A physical line break inside a
string literal produces a newline in the string's value -- the `\r` escape
denotes a literal carriage return -- so runtime behavior does not depend on
how git checks out line endings.

Indentation is significant. A block, such as a template's body, a struct
definition or an array literal's rows, is indented 4 spaces past the line
that opens it. Tabs are not allowed in
indentation. A struct's or table's header is written `: name ...`, its `:` 2
spaces left of the values and one space after it, so its names line up with
the values. Brackets don't join lines: a line that
ends in a comma or `=` continues on the next line when that line is indented
further, so a call's arguments can span lines; the arguments that start
continued lines line up with each other (see Arrays below).

```python
p = Person
  : name age
    "Ada" 36
```

A directory is the unit of compilation:

```text
math/
├── math.pt      # defines Square, etc.
└── func.spt     # uses them → compiles to ./math/func
```

Compile and run:

```sh
./pluto math
./math/func
```

---

## Templates and specialization

Templates are defined once with a clear input/output contract. The first line declares the output and input — the indented body describes the transformation.

Think of a template as a **black box**: data flows in through inputs, gets transformed, and flows out through outputs. Outputs work **by reference**. A caller may pass a variable as an input and also name it as a destination; the input keeps the variable's value for the whole call, and the variable receives the result after every right-hand side of the assignment has been evaluated.

`math.pt`
```python
# y is the output (writable), x is the input (read-only)
y = Square(x)
    y = x * x
```

Inputs are read-only — they flow in. Outputs flow out: the template may read one only after assigning it unconditionally, as in `sq = x * x` followed by `cube = sq * x`; before that, use a local. A caller may reuse a variable as both argument and destination, `a = Square(a)`.

Every body that runs assigns every output on every path. A write under a condition, from a value that can fail, or driven by a range that may be empty can be skipped, so it needs a default first. A function keeps an old value only through an input its caller passes:

```python
y = Fib(n)
    y = n
    y = n > 1 Fib(n - 1) + Fib(n - 2)

out = Maybe(prev, x)
    out = prev
    out = x > 0 x
```

`a = Maybe(a, -1)` keeps `a`. A call therefore either writes all of its outputs or does not run at all: when an argument fails, when the statement's condition fails, or when its range is empty.

```python
out, seen = Fold(current, item)
    out = current + item
    seen = current

value = 10
value, seen = Fold(value, 5)  # value = 15, seen = 10
```

`seen` is 10 whichever statement comes first, since `current` keeps its value for the whole call. In a ranged call, each iteration's `current` is the previous iteration's result: from 10, `value, seen = Fold(value, 1:3)` gives `value = 13, seen = 11`.

### Generics by use

Call `Square` with different types — Pluto compiles a specialized version for each:

`func.spt`
```python
arr = [1 2 3 5]

# Basic specializations
a = Square(5)            # int specialization
b = Square(2.2)          # float specialization
c = Square(arr)          # squares each array element
a, b, c

# Range, mask, and filter (non-collected)
d = Square(1:3)          # range: final iteration result
e = Square(arr[1:3])     # range-indexed array: final iteration result
f = Square(arr > 3)      # element-wise mask: each element kept where > 3, else 0
g = Square(arr[1:3] > 3) # range-indexed filter: final iteration result
d, e, f, g

# Accumulation forms
h = [Square(1:3)]          # range collection
i = [Square(arr[1:3])]     # range-indexed collection
j = [Square((1:3) > 1)]    # conditional range collection
k = [Square(arr[1:4] > 2)] # conditional range-indexed collection
h, i, j, k
```

Output:

```text
25 4.84 [1 4 9 25]
4 9 [0 0 0 25] 0
[1 4] [4 9] [0 4] [0 9 25]
```

No generics syntax, no type parameters. Write the template once — call it with a scalar, an array, or a masked array. `arr > 3` masks the array element-wise — each element kept where it's greater than 3, else 0 (same length) — and passes that through.

Generated code is equivalent to handwritten specialized code. There is no runtime overhead.

---

## Ranges as the execution primitive

A range literal binds an execution domain:

```python
i = 0:5
copy = i                   # same bounds, independent named driver
values = [copy]            # [0 1 2 3 4]
last = i + 0               # 4
lastSquare = Square(i)     # 16
i                          # prints the descriptor: 0:5
```

A bare range is a value, written as a literal or held by a name: an assignment
without a gate copies it, and print shows its descriptor unless another
argument on the line loops over it. Using it under a gate or in an operation
creates a ranged computation: the assignment keeps the final yield, brackets
materialize all yields into an array, and passing it to a template executes
the call once for each value. The
compiler can map these operations to SIMD instructions — this is range-driven
auto-vectorization. Each named Range binding is a distinct driver: different
names form a cartesian domain when consumed together, even when their bounds
are equal. A function cannot return a range; it returns the bounds, and the
caller builds the range.

Range-indexed array access follows the same rule:

```python
arr = [10 20 30 40]
i = 1:4
last = arr[i]       # 40
selected = [arr[i]] # [20 30 40]
```

Data-parallel execution without explicit loop syntax.

---

## Arrays

Arrays use bracket syntax with no commas:

```python
x = [1 2 3 4 5]
y = [1.1 2.2 3.3]
```

Arrays are bounds-checked: an invalid index never reads outside array storage.
In a scalar range stream, invalid selection points yield nothing; inside `[]`,
they zero-fill to preserve shape. Comparisons like `arr > 2` produce
element-wise masks (each element kept where it holds, else 0) that work
anywhere an array does.

The same bracket syntax infers higher-rank arrays and tables without a type keyword:

```python
matrix = [
    1 2
    3 4
]

cube = [
    [1 2] [3 4]
    [5 6] [7 8]
]

scores = [
  : Name Score
    "Ada" 10
    "Lin" 12
]
```

Inline literals such as `[1 2 3]` contribute one array axis. A block literal,
where `[` is followed by a newline, contributes row and column axes even when
it contains one row. Thus the matrix above is equivalent to
`[[1 2] [3 4]]`. Pluto has no line continuation character: an inline array
has one row, however long, and a literal whose `[` ends its
line is a block, with its rows 4 spaces past the line that
holds the `[`, and `]` on its own line at that line's column, however many
lines the statement spans. Array-valued cells stack
recursively
while storage remains flat and row-major. Ragged literals are compile errors.
A line breaks only after a comma or `=`, before a line indented past its block,
so a call's arguments or an assignment's names and values can span lines, each
list's continued items lined up with each other; any
other line break in an expression, a grouped expression or an index included,
is an error unless it is inside a block literal or a multi-line string.

A header row produces a columnar table, with named columns projected as arrays
such as `scores.Score`. The header goes on its own line after `[`, with all
its column names on that line. Its `:` hangs 2 spaces left of the rows, with one
space after it, so the first header aligns with the first value; spacing within
header and data rows is otherwise non-semantic.

An empty array states its element type with a zero value after its brackets:
`[]0`, `[]0.0` or `[]""`, or `[]x` for the type of a variable `x`. It prints as
`[]`, can be passed to functions, and concatenates with arrays of its element
type. Assigning it to a variable of that type empties the variable's value; a
variable's type is fixed by its first assignment, so no later line supplies a
missing element type.

**Current implementation limit:** the compiler temporarily rejects array
ranks above 64 with a positioned diagnostic
(`array rank 65 exceeds the current compiler limit of 64`). Rank is not
restricted by the language definition — today's type mangle and array
descriptor grow with rank, so very high ranks made compilation
pathologically slow. The limit will be raised or removed with
[#90](https://github.com/thiremani/pluto/issues/90)'s compact rank encoding,
fixed-size descriptor, and input-complexity fuses.

See [Pluto Array Semantics](docs/Pluto%20Array%20Semantics.md) for complete
inference, shape, indexing, empty-value, and table rules.

String-array elements print quoted so boundaries stay unambiguous:

```python
words = ["hello" "hello world" ""]
words  # ["hello" "hello world" ""]
```

Float elements print with 6 significant digits to keep arrays, matrices and
tables short, where a single F64 prints up to 15:

```python
x = 3.14159265358979
x, [x]  # 3.14159265358979 [3.14159]
```

Compatible scalar format specifiers lift element-wise over arrays of any rank,
which keep their layout. For example,
`"-ints%4d"` pads every integer, `"-values%7.2f"` formats every float,
`"-values%.15g"` prints every float with up to 15 digits, and
`"-ints%#x"` prints every integer in hexadecimal. String arrays stay quoted by
default; an explicit `"-words%s"` prints their elements without quotes.

A table formats the columns a specifier fits and prints its other columns as
usual, so `"-scores%.2f"` formats the float columns of `scores`. A specifier
that fits no column is a compile error, as one that does not fit an array's
elements is. The exception is `%s`: on an array or a table that holds no
strings it formats the value's whole text, so `"-ints%12s"` pads the entire
array.

An unescaped `%` immediately after a resolved marker starts a strict format specifier. Use `%%` or
`\%` for a literal percent after a value, so `"Progress: -n%%"` prints a value followed by `%`;
`-n%05d` applies custom formatting and `-n% d` reserves a leading space for a positive number.
Dynamic width and precision identifiers such as `(-width)` must be defined `I64` values. Scalar
strings remain unquoted by default. Use the Pluto `%q` formatting
conversion when a quoted, escaped scalar representation is needed: `"-word%q"`. On `Str`, `%x` and
`%X` encode each byte as two hexadecimal digits; `% x` separates bytes and `%#x` adds the
`0x` prefix. Precision on `%s`, `%q`, and string `%x`/`%X` counts input bytes before quoting or hex
encoding. String markers
retain their normal scope semantics: `-name` interpolates when `name` is defined; use `\-name` when
literal marker-like text is required. Escape-produced characters remain literal during marker parsing,
so `\x2dname` is also literal. Supported escapes are `\\`, `\"`, `\-`, `\%`, `\n`, `\t`, `\r`, `\b`,
`\f`, the fixed-width byte escape `\xNN`, and the fixed-width Unicode escapes `\uNNNN` and
`\UNNNNNNNN`. `\xNN` inserts one raw byte, while `\u` and `\U` encode a Unicode code point as UTF-8:
`\xff` is the byte `ff`, whereas `\u00ff` and `\xc3\xbf` both produce `ÿ` (bytes `c3 bf`). NUL is
rejected in every form. Octal, malformed, and unrecognized escapes are compile errors; Unicode escapes
also reject surrogate code points and values above U+10FFFF. See [Pluto String and Formatting
Semantics](docs/Pluto%20String%20and%20Formatting%20Semantics.md) for the complete grammar and
validation rules.

---

## Function model

Functions are pure transformations:

- Inputs are read-only
- Outputs are writable
- Global constants allowed
- No hidden mutation

This keeps behavior predictable and easier to parallelize.

---

## Memory model

Pluto uses deterministic, scope-based memory:

- No garbage collector
- No null values
- No out-of-bounds access
- Memory freed when scope ends

Predictable performance with minimal runtime overhead.

---

## Concurrency direction

Pluto is designed so that:

- Structs are pure data
- Functions are transformations
- Inputs are read-only

This enables strong guarantees around race-free execution. The concurrency model is evolving but built around deterministic behavior.

---

## Building and Running

**Build the compiler:**

```bash
python3 build.py
```

If you prefer the conflict-safe command name locally:

```bash
python3 build.py -o plt
```

`build.py` reads the supported LLVM major from [`.llvm-version`](.llvm-version), sets the corresponding `byollvm` environment for its own subprocess, and does not mutate your shell. If you prefer to call Go directly:

```bash
eval "$(python3 scripts/llvm_env.py --shell)"
go build -o pluto
```

**Compile a directory:**

```bash
./pluto tests           # Compiles all .spt files in tests/
./tests/helloworld      # Run the compiled executable
```

**Run tests:**

```bash
python3 test.py                              # Full E2E suite
python3 test.py --leak-check                 # Full suite + memory leak detection
eval "$(python3 scripts/llvm_env.py --shell)"
go test -race ./lexer ./parser ./pir ./compiler    # Unit tests only
```

**New project setup:**

Add a `pt.mod` file at your project root to define the module path:

```
module github.com/you/yourproject
```

Pluto walks up from the working directory to find `pt.mod` and treats that directory as the project root.

Module paths, project-relative directories, and script basenames must satisfy
Pluto's portable naming rules; see [Path Validation](<docs/Pluto C ABI Spec.md#11-path-validation>).

**Other commands:**

- `./pluto -version` (or `-v`) — show version
- `./pluto -clean` (or `-c`) — clear cache for current version
- `./pluto -emit-ir [directory]` — also write linked pre-optimization script `.ll` files to the cache
- `./pluto -emit-pir [directory]` — also print the statement plans (PIR) for statements routed through PIR; currently assignments of ordinary expressions — scalars, bare Range descriptors, strings, array and table literals, struct and table values, field and column reads, and calls whose arguments are ordinary expressions, with one output or several — to local, discard or function output targets, assignments whose value also reads an array index outside an array literal and a call argument, assignments whose value is a `||` fallback after a value holding such a read, and prints whose arguments are such ordinary expressions, at the script root and in the body of a function without a range parameter; an index read's eval prints `[on-oob=skip]`, and each target it feeds prints what it holds when the read is out of bounds, `[on-skip=keep]` or `[on-skip=zero]`; a fallback prints as a `first` with each side after the first under a `fallback` label, and a side with a fallback after it prints `[on-oob=fallback]`; a side of a `first` prints as the node it is — an `eval`, a `check`, or a `last` for an `&&`, which binds no outcome of its own, so its head line sits where the outcome line would have gone; an assignment gated by one comparison plans too: the comparison prints as a `check`, the values sit under the `gate` that takes it, and each target prints what it holds where the gate rejects; a comparison as an assignment's value prints as a `check` too, whose left operand the target takes where the comparison holds; an `&&` of comparisons prints as one `last` with each side after the first under a `next` label, as a gate's condition, as an assignment's value ending in a plain value or a comparison, or as one side of a `first`; an `||` plans as a gate's condition and as a side of an `&&` too, a `first` that binds no outcome where it sits inside a `last`, so the two nest in each other to any depth; an index read as a gate, among a gate's conjuncts or before an `&&`'s final side prints as an `eval` that is only tested, which yields where its index is in bounds; a condition under an operator that makes a number, in another comparison's operand, in an index or in a range's bound prints as a node of its own before the `eval` or `check` that takes it, except an `&&`, which stays in the text of that `eval` or `check` while the conditions and index reads in its sides print before it; statements gated by anything else, other conditional values (such as a string that an operator makes from a condition), range-driven statements, prints with an index read, every statement of a function body that a range parameter drives, array literals with an index read in a cell, and calls given a range or an argument that can fail, still use legacy lowering and print no plan; the script's plans print first, then each function's, indented under one `function` header
- `./pluto -emit-pir=expanded [directory]` — as `-emit-pir`, with ownership annotations, each commit mapping's derived transfer, and the derived releases
- `PLUTO_TARGET_CPU` defaults to `native`; set it to a CPU name or `portable` to override host CPU tuning

---

## Requirements

- Go 1.27+ (`go.mod` names the preferred toolchain; CI and release jobs enforce that exact version)
- Building on macOS requires macOS 13 (Ventura) or later, the Go 1.27 host minimum; the deployment target of release binaries is not yet pinned
- Development libraries and tools for the LLVM major recorded in [`.llvm-version`](.llvm-version): `llvm-config`, `clang`, `clang++`
- Python 3.x (for build/test helpers)
- Leak check tools (only for `python3 test.py --leak-check`):
  - Linux: `valgrind`
  - macOS: `leaks`

Pluto builds against LLVM through CGO. [`.llvm-version`](.llvm-version) is the single source of truth for the supported major; print it without requiring an LLVM installation with `python3 scripts/llvm_env.py --llvm-version`.

`python3 build.py` and `python3 test.py` derive the required `byollvm` flags from `llvm-config` for their subprocesses. The helper prefers an explicit `LLVM_CONFIG`, derives the LLVM tool directory from that executable, and verifies that `llvm-config --version` has the pinned major. A mismatch stops the build with an error instead of mixing headers, libraries, and tools from different LLVM installations. Direct LLVM-dependent Go commands (`go build`, `go test`, and `go vet`) must first load the same environment with `eval "$(python3 scripts/llvm_env.py --shell)"` (or set an equivalent `byollvm` environment explicitly, with `-tags=byollvm,llvm<major>` in `GOFLAGS`, since go-llvm does not detect the major itself); otherwise Go can select the dependency's default LLVM major instead of [`.llvm-version`](.llvm-version).

---

## Installation

<details>
<summary><strong>Linux</strong></summary>

Install the pinned LLVM major from apt.llvm.org:

```bash
LLVM_VERSION="$(python3 scripts/llvm_env.py --llvm-version)"
wget https://apt.llvm.org/llvm.sh
chmod +x llvm.sh
sudo ./llvm.sh "$LLVM_VERSION"
sudo apt install "llvm-${LLVM_VERSION}-dev" "clang-${LLVM_VERSION}" "lld-${LLVM_VERSION}"
export PATH="/usr/lib/llvm-${LLVM_VERSION}/bin:$PATH"
```

Build and test:

```bash
python3 build.py
python3 test.py
```

</details>

<details>
<summary><strong>macOS (Homebrew)</strong></summary>

```bash
LLVM_VERSION="$(python3 scripts/llvm_env.py --llvm-version)"
brew install "llvm@${LLVM_VERSION}" "lld@${LLVM_VERSION}"
LLVM_PREFIX="$(brew --prefix "llvm@${LLVM_VERSION}")"
export PATH="${LLVM_PREFIX}/bin:$PATH"
export LLVM_CONFIG="${LLVM_PREFIX}/bin/llvm-config"
```

Build and test:

```bash
python3 build.py
python3 test.py
```

</details>

<details>
<summary><strong>Windows (MSYS2 UCRT64)</strong></summary>

Install [MSYS2](https://www.msys2.org) and use the "MSYS2 UCRT64" shell.

Install the LLVM toolchain and Python from MSYS2 — not Go: the MSYS2 Go package is a rolling build that can lag the toolchain [`go.mod`](go.mod) prefers, so the release workflow does not use it either:

```bash
pacman -S --needed mingw-w64-ucrt-x86_64-{llvm,clang,lld,python}
```

Install Go for Windows from [go.dev/dl](https://go.dev/dl/) at the version named by the `toolchain` line in [`go.mod`](go.mod), then expose it inside MSYS2 by inheriting the Windows `PATH`: set `MSYS2_PATH_TYPE=inherit` before launching the shell, or start it with `C:\msys64\msys2_shell.cmd -ucrt64 -use-full-path`. Confirm the shell sees that toolchain:

```bash
tr -d '\r' < go.mod | grep -x "toolchain $(go version | awk '{print $3}')"
```

Quick build:

```bash
python build.py
```

Manual build/test:

```bash
eval "$(python scripts/llvm_env.py --shell)"
go build -o pluto.exe
python test.py
```

Notes:

- On Windows the produced binary is `pluto.exe`.
- The MSYS2 package name is unversioned; the environment helper verifies that its `llvm-config` major matches [`.llvm-version`](.llvm-version).

</details>

---

## Status

Pluto is under active development.

**Working today:**

- 🎯 Template specialization
- 📊 Arrays and ranges
- 🖥️ Native binaries
- 🧞‍♂️ Cross-platform builds

**In progress:**

- 🧵 Concurrency model
- 🧰 Tooling
- 📘 Documentation

---

## Repository structure

| Path | Description |
|------|-------------|
| `main.go` | CLI entry point |
| `ast/` | Abstract syntax tree definitions |
| `lexer/` | Tokenizer with indentation-based syntax |
| `parser/` | Recursive descent parser |
| `compiler/` | Type solving, IR generation, LLVM emission |
| `runtime/` | Embedded C runtime linked into executables |
| `tests/` | End-to-end tests (`.spt` inputs, `.exp` expected outputs) |

---

## Architecture

- **Two phases:** CodeCompiler parses `.pt` files and saves function templates and constants; ScriptCompiler compiles specialized versions for each usage in `.spt` files (if not already cached).
- **Automatic pipeline:** generate IR → optimize `-O3` and emit objects in-process with LLVM → link with cached runtime objects via `clang` — all handled transparently.
- **Module resolution:** walks up from CWD to find `pt.mod` and derives module path.
- **Cache layout** (versioned to isolate different compiler versions):
  - `<PTCACHE>/<version>/runtime/<hash>/` for compiled runtime objects
  - Default host CPU builds: `<PTCACHE>/<version>/<module-path>/{code,script}`
  - Non-default `PLUTO_TARGET_CPU` builds: `<PTCACHE>/<version>/target_cpu-<setting>/<module-path>/{code,script}`

---

## Troubleshooting

<details>
<summary><strong>Common issues</strong></summary>

**`undefined: llvmHostCPUName` or `undefined: llvmHostCPUFeatures` during build:**
- Use `python3 build.py` / `python build.py`, or run `eval "$(python3 scripts/llvm_env.py --shell)"` before direct LLVM-dependent Go commands

**Missing LLVM tools:**
- Print the required major with `python3 scripts/llvm_env.py --llvm-version`, then verify matching `llvm-config` and `clang` are on PATH

**LLVM version mismatch:**
- Point `LLVM_CONFIG` at the pinned installation's `llvm-config`; the helper derives the matching tool directory and rejects a different major

**Stale cache behavior:**
- Clear current version: `./pluto -clean`
- Clear all versions:
  - macOS: `rm -rf "$HOME/Library/Caches/pluto"`
  - Linux: `rm -rf "$HOME/.cache/pluto"`
  - Windows: `rd /s /q %LocalAppData%\pluto`
- Override cache location with `PTCACHE` environment variable
- Override host CPU tuning with `PLUTO_TARGET_CPU` (`portable` disables the default `-mcpu=native` path)

**Encoding issues on Windows:**
- Run from the MSYS2 UCRT64 shell; the runner decodes output as UTF-8

</details>

---

## Contributing

- Commit style: [Conventional Commits](https://www.conventionalcommits.org/) (e.g., `feat(parser): ...`, `fix(compiler): ...`)
- PRs: include a clear description, linked issues, and tests for changes
- Go formatting: `go fmt ./...`
- Run tests before submitting: `python3 test.py`

---

## License

Pluto is licensed under the Apache License 2.0 with LLVM Exceptions
(`Apache-2.0 WITH LLVM-exception`). See [LICENSE](LICENSE).

The exception allows Pluto-owned runtime code embedded in compiler output to
be redistributed without the requirements in Apache 2.0 Sections 4(a), 4(b),
and 4(d). Compiler distributions and Pluto source remain subject to the full
license. Third-party code always retains its own license; see the
[runtime dependency policy](runtime/THIRD_PARTY.md).
