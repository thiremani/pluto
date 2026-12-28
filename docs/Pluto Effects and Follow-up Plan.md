# Pluto Effects and Follow-up Plan

Recorded 2026-09-05. Implementation baseline: Pluto `840b147` (PR #101).
This is a follow-up work plan, not a claim that the work below is implemented.
Its first priority, incoming-output seed dependencies, has since been resolved
by a language rule instead of an analysis (section 1).

See [§4](#4-remaining-work-order) for the current compiler priorities and the
parallel work in `bench`.

## PR #101 at the original review

PR #101 is suitable for approval as the first Step 4 slice: heap ownership for
the admitted script-root assignments. Commit `840b147` changes comments and
prose only. At review, both head CI checks passed and the PR was mergeable.
Earlier independent race tests and the full leak suite passed, 76/76.

The seed, formatting, arithmetic, and collector issues below exist outside the
new slice; they do not require expanding #101. One nonblocking PR-description
phrase remains: Review Round 4 should name RHS semantic type, merged target
type, and stored type separately, as the corrected code comment already does.

## 1. Seed dependencies: resolved by the output-read rule

Resolved by a language rule instead of an analysis
([PR #104](https://github.com/thiremani/pluto/pull/104), superseding the closed
[PR #102](https://github.com/thiremani/pluto/pull/102)): a declared output is
readable inside its template only after it is definitely assigned, so a body
that writes `y = x > 0 x` and then `y = y + 1` is rejected at the read. Since
#123, every body that runs writes every output, so only a callee-owned range
that runs no iteration needs the destination's old value, and ABI 3.0
([#69](https://github.com/thiremani/pluto/issues/69)) gives the hidden seed,
the write markers and destination-seeded staging slots only to such a call.
A caller can explicitly connect an input to an output by reusing the same
binding: later statements then observe
writes through that output, in ordinary and ranged calls alike. Inputs are
read-only bindings, not frozen values. No per-iteration input snapshot is
needed. Sharing is a compile-time fact of each call site and lowers to a
private alias variant of the specialization, so the native calling convention
stays independent of body effects. It is not unchanged: range-bearing
variants on master carried hidden alias selectors, and removing them changes
those prototypes, recorded as ABI 2.1 in
[the C ABI specification](./Pluto%20C%20ABI%20Spec.md). Still outstanding on
that boundary: a native caller that passes one address as both an input and an
output shares them only within the called body, because a nested Pluto call
stages its outputs. A generic pointer entry that resolves unknown sharing at
run time, alongside the private variants, would close that gap; nested
staging would still need alias handling inside it. The canonical description
of the language rule is in
[the memory model](./Pluto%20Memory%20Model.md) under "Parameters and Outputs".

The storage mismatch filed as
[issue #103](https://github.com/thiremani/pluto/issues/103) is addressed by
specializing binding arguments on their merged storage type and revisiting
calls when a later assignment widens that storage. With stable inputs,
`s = "a"` followed by `s, prev = FoldStr(s, "b")`, where the body writes
`out = current ⊕ item` before `seen = current`, produces `ab a`. In a ranged
call, a shared output takes its input's storage inside the private alias
variant, preserving sharing without changing unrelated input types. These
cases are covered by `tests/alias_input`.

Seed-readable outputs, which would let a body read an output before assigning
it, are not planned ([issue #105](https://github.com/thiremani/pluto/issues/105)):
a function that needs its destination's previous value takes it as an input,
and the caller shares the destination with it.

**Decided 2026-09-28 ([issue #123](https://github.com/thiremani/pluto/issues/123)).**
Every body that runs writes every output, sharing is decided only at the call
site, and inputs keep their values within an invocation, which reverses the
live references described above. Definite outputs, the per-template flow
checks, stable inputs
([#144](https://github.com/thiremani/pluto/issues/144)) and ABI 3.0
([#69](https://github.com/thiremani/pluto/issues/69)) are implemented. Since
no body observes an output write through an input, the nested-call gap above
no longer arises for Pluto callers; the C ABI Spec §5 states what a native
caller that passes one address as an input and an output sees. The Memory
Model's "Parameters and Outputs" and "Call Site" state the rules, and the C
ABI Spec §5 describes ABI 3.0.

## 2. Formatting: `%n` removed

Resolved by removing `%n` ([#109](https://github.com/thiremani/pluto/issues/109))
instead of modeling it as a write. It was the only way to write a variable
from inside an expression, so formatting now has no write effects to track:
a print or a formatted string only reads. `%p` stays as a read-only debugging
aid that prints a string's or an array's storage
([#131](https://github.com/thiremani/pluto/issues/131)). If counting formatted
bytes becomes a real need, design it as an explicit count output.

## 3. C ABI: access contracts and trust

A C calling convention specifies representation and calling mechanics. Passing
a value indirectly does not imply a source-level write. Pluto-to-Pluto calls
can retain analyzed effects even when their machine-level arguments are pointers.

Arbitrary external C implementations are a trust boundary. Pluto can enforce
its call-site rules against a declared wrapper contract, but a header or pointer
type alone cannot prove that the C implementation honors it. `const T *` is useful
information, not a complete guarantee about aliases, globals, or retained pointers.

Recommended foreign-binding model:

| Contract | What the Pluto caller can assume |
| --- | --- |
| Verified/read-only wrapper | Reads declared regions; writable access must not occur through another alias either |
| Write/output wrapper | May write declared regions; definite initialization requires a separate guarantee |
| Read-write wrapper | Reads old contents and may change declared regions |
| Unknown external function | Conservative may-read/may-write plus unknown nonlocal effects; cannot be treated as pure or freely parallelized |

For an unknown pointer parameter, assume possible reads **and** writes, never
`MustWrite`. Also resolve capture/retention, freeing/ownership transfer, bounds,
returned aliases, callbacks, blocking, and global/resource effects before
exposing a safe wrapper. Passing no pointers does not prove an external function
has no side effects. Reject unsafe combinations in the safe interface rather
than assuming pessimistic dependency tracking makes arbitrary C memory-safe.

Begin with curated bindings. A wrapper may copy a read-only value into temporary
storage when the foreign contract allows that, but the wrapper must also know
the buffer bounds and lifetime. Copying alone cannot contain arbitrary memory
corruption, pointer retention, or global effects. Untrusted native code requires
an isolation boundary if enforcement rather than contractual trust is needed.

Emit LLVM memory/alias attributes only when their stronger contracts hold.
They license optimizations; they do not install runtime enforcement. See
[the current C ABI specification](./Pluto%20C%20ABI%20Spec.md)
and [ABI stability plan](./Pluto%20ABI%20Optimization%20Plan.md).

## 4. Remaining work order

### Next compiler changes

As of 2026-12-27, master `98c24b6` includes the tenth slice of Step 6
(PR #199). Follow the
[PIR migration roadmap](./Pluto%20IR%20Plan.md#16-migration-roadmap) for the
scope of each step. Record the resolving PR beside each completed item.
Start the [prime benchmark](#prime-trial-division) in parallel.

- [x] Finish [#194](https://github.com/thiremani/pluto/pull/194). When a check
  contains `&&` under an operator, run the tests first and evaluate the final
  operand in source order with the rest of the work.
- [x] Integrate [#195](https://github.com/thiremani/pluto/pull/195) on top (#194).
  In `continueSelections`, keep #194's `selectionValue{sel: sels[0], out: value}`
  and #195's `readDrops` and `exitDrops` lookups. Compare expanded plans and
  LLVM IR against #194 and run the combined race and leak suites.
- [x] Make `CFG.collectReads` append into one list in source order
  ([#197](https://github.com/thiremani/pluto/pull/197)). Use
  `BenchmarkCompileReadChain` to check allocation growth as the chain doubles.
  Preserve read order, source positions and diagnostics.
- [x] Index the plan's `Tested`, `Skipped` and `Unneeded` drops by outcome
  once per statement (#197), and `Discarded` with them. Releasing what each
  eval or check left over scanned all three, so a statement with many owned
  tests, such as string reads an `&&` tests, took time quadratic in them. The
  release block scanned `Discarded` for every source, so discarding a long `||`
  chain took time cubic in its sides.
- [x] Fix [#113](https://github.com/thiremani/pluto/issues/113) in the solver
  before moving loops (#196). Decline a callee-owned `ArrayRange` when its array
  expression reads a destination of the call. In the issue's `Shrink` fixture,
  both `a[0:8]` and `a[0:8] + 0` must give `[20]`. An explicit snapshot must
  still give `[370]`. Cover computed array expressions too.
- [x] Borrow string elements ([#199](https://github.com/thiremani/pluto/pull/199)).
  Copy an escaping element before releasing its owner, including when the
  same assignment replaces the array. Loops, prints and call arguments borrow
  them too.
- [x] Read a matrix cell in place (#199). `m[i][j]` copied row `i` out of the
  flat buffer to read cell `j` out of the copy. It now reads the row through a
  view of the buffer, in loops too, and borrows a string cell from `m` as a
  string element read borrows from its array. A planned statement borrows a
  whole row or a table column the same way. A print or a call argument still
  copies a row it reads for itself, except in a loop whose range is known to
  fit the matrix.
- [x] Plan a condition under an operator where numbers come out of it
  ([#204](https://github.com/thiremani/pluto/pull/204), for
  [#161](https://github.com/thiremani/pluto/issues/161)'s rows 2–3), a
  comparison inside another one's operand, and a condition in an index or a
  range bound. Checks that call, divide or allocate nothing now run before those
  that do.
- [ ] Finish Step 6 and the outstanding Step 4 and 5 cases as their dependencies
  land. Cover the strings and arrays an operator makes from a condition (#161's
  rows 2–3 in their string and array forms), then failing call arguments (matrix
  row 6c), then non-ranged prints as calls.

### Step 7 and the rest of the migration

Split Step 7 into reviewable changes. Add golden plans and end-to-end cases
for each, update the [capability matrix](./Pluto%20PIR%20Capability%20Matrix.md)
and run `python3 test.py --leak-check` before and after each cutover.

| Slice | Work | Acceptance check |
| --- | --- | --- |
| 7.1 | RHS-local domains | Capture bounds once. Test empty, descending and overflow-boundary ranges. Validate unique domain and carry names as each node lands (invariant 24). |
| 7.2 | Scalar carries | Siblings in a shared domain read the same iteration-start snapshot and advance simultaneously. Test swaps and an empty range that keeps the old target. |
| 7.3 | Ranged gates and conditional values | A rejected point advances nothing. A skipped slot keeps its carry while other slots can advance. Cover [#160](https://github.com/thiremani/pluto/issues/160), [#118](https://github.com/thiremani/pluto/issues/118) and #161 row 4. Check for duplicate calls and leaks, including on empty ranges. |
| 7.4 | Callee-owned ranges | Caller and callee placement agree. Empty or wholly out-of-bounds calls preserve their outputs while independent siblings still commit. Resolve [#155](https://github.com/thiremani/pluto/issues/155) as described below. |
| 7.5 | Heap carries | Borrow the seed. Release replaced owned values exactly once. An empty or wholly rejected domain leaves the target untouched. |
| 7.6 | Carried appends | For a single consuming reader, copy the borrowed seed once, then append in place. Test buffer growth and count copies as the range grows. |

For #155, prototype one `didExecute` bit first. Compare it with the existing
seed and write markers and a caller-side admission check. Test the check
against actual iteration across lengths, strides and extreme bounds. Choose
the ABI after checking parity and measuring scalar and heap results.

- [ ] **Step 8** covers collectors and remaining prints. Pin failed cell
  shapes ([#88](https://github.com/thiremani/pluto/issues/88)) and decide how
  nested collectors interact with a gate that reads a carry
  ([#183](https://github.com/thiremani/pluto/issues/183)).
- [ ] **Step 9** finishes removing legacy helpers as their last users migrate.
  First verify that every affine case can use Step 5's checked PIR path.
- [ ] **Step 10** restores proven affine fast paths with a checked fallback
  and removes the capability router.

### Prime trial division

- [x] In [bench](https://github.com/thiremani/bench), validate every timed
  sample against `expected.txt`. Test a bad first sample followed by a good
  one. A mismatch must fail the run and prevent snapshot publication
  (bench `03f824b`).
- [ ] Add `benchmarks/primes` for Pluto, C++ and Python first. Visit
  every integer in `[2, 1_000_000)` in order. Build the divisor table while
  visiting candidates below 1,000, then use it read-only. Include construction
  in the run. Try primes while `p <= x ÷ p` and allow early exit on a factor.
  Print the count and last prime on one line, `78498 999983`. Check small
  bounds and both sides of prime squares against an independent sieve.
- [ ] Record a fresh-process baseline with a freshly built Pluto, compiler
  revisions and host details. From `bench`, run
  `python3 scripts/benchmark.py primes --pluto ../pluto/pluto --repeat 10 --warmup-runs 5`.
  Keep experimental IR timings separate from published results.
- [ ] In Pluto, add the single-pass version as a compiler regression case.
  Pass the growing table through `Visit(primes, used, last, 2:n, n)`, return
  it unchanged on most iterations and append only primes needed as divisors.
  Count copies and loop iterations separately from timing. At `0dbb845` the
  original program emits one initial copy and two per candidate, or 1,999,997
  copies for 168 appends. Of 118,654,621 divisor iterations, 104,727,220
  occur after a factor has been found. Track reductions in these costs while
  checking that the result stays correct.

### Optimizations to measure separately

1. Forward unchanged arrays across calls. Step 7.6 covers a local carry.
   Reusing a buffer across `Visit` also requires proving that the caller can
   give it up and the callee has finished reading the old contents (PIR §6).
2. Done for reads (#199): compiled code loads an array's length and elements
   itself, so LLVM reuses a stable buffer address and length. Every bounds
   check stays until a proof covers the access. Writes still call the runtime.
3. Try ending `ok = Check(ok, x, primes, 0:count)` once `ok` reaches zero.
   Prove that every remaining invocation preserves all outputs and observable
   behavior, including prints, runtime stops and cleanup. Test a second output
   that keeps changing and a call that still prints. Both must keep running.
4. Explore collector fusion after Step 8, then SIMD and parallel execution
   where dependence and effect analysis establish independence.

### Language direction after PIR

Keep expressing loops through range arguments. Reserve the proposed indented
block after a call for contexts. Use small numerical programs throughout the
migration. As PIR stabilizes, formalize simultaneous commit, per-slot yielding,
deterministic range order and ownership transfer.

1. Extend simultaneous commit to fields, indices, ranges and columns (PIR §18).
2. Implement guarded early returns and a minimal test runner. Test that a
   failed assertion is recorded even when a comparison yields nothing.
3. Implement [local modules](./Pluto%20Module%20Design.md) and cross-module
   specialization, then contexts, member functions and writable arguments.
4. Add C bindings with explicit resource lifetimes, grow the standard library
   through applications, then tackle deterministic concurrency.

**Proposed early return.** Start with a non-ranged RHS guaranteed to yield
every slot. In `data, err == "" = GetData(path)`, commit all outputs together,
then check the new `err`. On failure, preserve the error, release owned
temporaries and exit the current scalar invocation, even inside a callee-owned
loop. Check definite assignment of every function output on every exit.
Reject a potentially skipped RHS so a stale success value cannot pass.
Use ordinary strings or error codes for failures. Keep this proposal separate
from the compiler optimization that ends an inactive loop.

### Related work and earlier decisions

| Work | Completion criterion / existing reference |
| --- | --- |
| Seed/effect correctness | Section 1; resolved by the definite-assignment rule for output reads in [PR #104](https://github.com/thiremani/pluto/pull/104); flow-versus-slot call specialization is [#103](https://github.com/thiremani/pluto/issues/103). Definite outputs and per-template flow checks are done ([#123](https://github.com/thiremani/pluto/issues/123)), and so are stable inputs ([#144](https://github.com/thiremani/pluto/issues/144)) and ABI 3.0 ([#69](https://github.com/thiremani/pluto/issues/69)), ahead of PIR Step 4's call slice |
| `%n` effect contract | Done: `%n` removed (section 2, #109) |
| Output path protection | Done ([#80](https://github.com/thiremani/pluto/issues/80)): a script's executable replaces only a missing path or a native executable, never `pt.mod`, a source file, a directory or a symlink, and links through a fresh directory renamed into place |
| Numeric edge behavior | Done ([Pluto Numeric Semantics](./Pluto%20Numeric%20Semantics.md)): `x ÷ 0` and `x % 0` stop the program, `MIN ÷ -1` is `MIN`, shift counts use their low 6 bits, and F64 `!=` is true for NaN. Until PIR's checks-first work, a zero divisor reads the active bounds guards before stopping, which that work is planned to replace. The count and allocation audit found one reachable overflow, an outer dimension from zero-width `⊕`, which now aborts. Range iteration and the affine bounds guard were done in [#156](https://github.com/thiremani/pluto/issues/156): neither wraps on `I64` overflow, and a step the compiler proves is 0 is a compile error |
| Benchmark correctness | See [Prime trial division](#prime-trial-division) for the harness fix and the first case to add. |
| Independent PIR construction | Build plans from backend-independent binding facts without prior LLVM emission; extract shared storage-state transitions rather than maintain competing state authorities |
| Remaining PIR capabilities | Continue plan section 16 in slices; give checked failure, fallback, mixed writes, and shaped collectors explicit regression milestones |
| String flavors in expanded PIR (after PR #101) | Presentation-only follow-up: expanded `-emit-pir` spells `StrG`/`StrH` where the concise view and diagnostics keep `Str`, via a type formatter the compiler passes to the renderer (like the compatibility function) — never wrapper type objects, which would break the validator's compiler-type assertion; recursive through arrays, tables, and struct fields (`[StrH]`, `Table[Name:StrH Score:I64]`); ownership annotations retained, since the flavor is the solver's semantic type, not current storage. Goldens: the `StrG → StrH` copy (`s = "hi"` into a heap-typed `s`) and the widened read `%t0 = eval borrowed StrG other`; plan §12 qualified accordingly |
| Self-assignment is an error (language rule, own PR) | Decided: reject an assignment whose slot maps an identifier directly back to itself — `x = x`, and `x, y = x, x` (error on the `x` slot); `x, y = y, x` stays valid. A compiler error, not a lint, matching the existing unused-write rejection. Narrow: identifier-to-same-identifier only; not `x = x + 0`, not indexed targets; gates do not change it (`x = c > 0 x` is the same no-op). Decide function outputs in the same PR — `res = res` leaves the value unchanged but counts as a write in the effect model. Implement in the solver/CFG pass beside the unused-write diagnostics, never in PIR (the router sees only accepted script-root statements). Diagnostic: "self-assignment to `x`; remove its matching target and value." Same PR rewrites the fixtures that use the pattern deliberately — `mem/mem.spt` (`d1, d2 = d1, d1`, `da1, da2 = da1, da1`) and `TestPlanGoldenDuplicateSource` — to `src, a, b = "new" ⊕ "!", src, src`, which still exercises one move and one copy of the old value; semantics-doc entry and CFG tests |
| Collector failure propagation | [Issue #88](https://github.com/thiremani/pluto/issues/88): `[arr[9] - arr[0]]` currently yields `[-10]` for `arr = [10 20]`; preserve absence until the cell consumer applies the specified zero policy |
| Cache identity and complexity | Continue [#83](https://github.com/thiremani/pluto/issues/83) and [#90](https://github.com/thiremani/pluto/issues/90); do not create duplicate backlogs |
| Website and language-status accuracy | Section 5; a focused documentation/example pass |
| Useful application and outside users | One small numerical/data tool; observe a few programmers installing, understanding, and modifying it |

Resolve changes to seeded outputs, default zip-min array arithmetic, or
evaluation order in explicit semantic PRs. Keep the accepted ABI and current
behavior coherent while implementing analysis fixes. As PIR gains scopes and
carries, preserve source origins and stable binding identities. Add explicit
effects before scheduling parallel work; byte buffers, structured errors,
resource handles, modules, and other features should follow application needs.

## 5. Website and the three foundations

The local website at `../pluto-lang.dev` already teaches all three ideas:
inference in `src/content/docs/start/mental-model.mdx`, reusable transformations
in `tour/functions/`, and simple data in `tour/structs.mdx` and
`tour/arrays/matrices-tables.mdx`. Reuse that material.

- [ ] Add a short foundations overview linking to those existing explanations.
- [ ] Demonstrate independent assignment copies with a runnable example using
  currently supported operations.
- [ ] Correct the claim that struct fields currently support arrays. Canonical
  definitions accept integer, float, and string literals; label broader field
  support as intended design until implemented.
- [ ] Use the read-only-input/explicit-output contract instead of claiming all
  functions are pure; functions can print.
- [ ] Distinguish independent value semantics from COW, eager copies, and
  ownership transfer. Correct present-tense COW/locking claims in the memory
  document; label concurrency as future work.
- [ ] Qualify zero-cost and SIMD claims. Explain compiler-managed backing
  buffers without promising that all reachable data is inline.
- [ ] Compile/run documented examples against a pinned compiler and check their
  outputs. Existing link/mapping checks and mocked UI tests are insufficient.
- [ ] Reuse the site's existing release/status and benchmark-refresh roadmap.
  The review inspected local source, not the deployment state.

## Evidence and references

The 2026-09-05 review read the supplied research PDF, three-foundations PDF, and
Markdown assessment. Recommendations in those documents were assessed as
proposals; they did not authorize implementing every suggestion.

Native probes built from `840b147` confirmed seed dependence, which then made a
caller diagnostic wrong (#104 has since rejected such bodies), `%n` parameter mutation, and the collector result above. A Python
probe against bench `019007ab` confirmed that its mismatch reporter returns
normally. Numeric guards, output paths, and struct-field limits were inspected
in source. No destructive output-collision probe was run. Local website review
used `d3a3db6`. These checks are targeted evidence, not an exhaustive safety audit.

Primary references for the foreign-boundary distinction:

- [LLVM parameter attributes and memory effects](https://llvm.org/docs/LangRef.html#parameter-attributes): effects are compiler contracts; absent function memory attributes permit reads and writes.
- [Rust FFI and safe wrappers](https://doc.rust-lang.org/nomicon/ffi.html#calling-foreign-functions): foreign declarations and implementations require explicit trust and wrapper obligations.

Use this file as the working backlog. Record the resolving PR next to each
completed item and update canonical semantics in the implementation PR; do not
let this snapshot become a competing language specification.
