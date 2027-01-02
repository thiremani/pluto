# Pluto PIR Capability Matrix

**Status:** Step 1 inventory, 2026-08-06

**Purpose:** The migration unit for [the PIR plan](./Pluto%20IR%20Plan.md) is a
capability combination, not a dispatcher branch. This file enumerates the
reachable combinations, what each currently routes to, which tests cover it,
which step migrates it, and the notable removable helpers it currently uses.
The actual helper-release inventory is plan §16 Step 9; the capability router
keys on the same axes — most are table columns, and a folded axis (literal
layout) is recorded in the Value kind of the rows it splits.

## 1. Axes

| Axis | Values |
| --- | --- |
| Gate | none, scalar, ranged |
| RHS flags (composable) | ordinary, conditional, checked, ranged, collector, call |
| Callee output effect (call rows) | all-`MustWrite`, any-`MayWrite` |
| Value kind | scalar, heap, multi-output, self-referential, Range descriptor, struct, table |
| Target kind | local, function output, discard (`_`), global constant, none (print) |
| Statement form | assignment, declaration, print |
| Domain role | none, RHS-local, shared gate, collector-local, function-owned, callee-owned |
| Literal layout (array and table literals) | inline (one source row), block (rows on their own lines: rank-2 arrays, tables) — not a table column; folded into Value kind on rows 2c and 36 |

**Callee output effect is a whole-call property.** A call with any `MayWrite`
output defers to Step 6 as a unit — argument evaluation, tuple failure, and
ownership are shared across its outputs, so individual slots cannot migrate
independently. An *argument* whose conditional or checked failure remains
unresolved (`MayYield`) likewise defers the whole call to Step 6 — row 6c is a
cross-cutting override of every call row, whatever the target or value kind:
the failure is resolved at the invocation boundary, and checks-first
evaluation (plan §3), which Step 6 builds, is what makes the combination
migratable. A fallback that resolves every failure leaves the
argument `MustYield` and outside this rule, though the router may still defer
it until its node is supported.

**After #123.** A body that runs writes every output, so every non-ranged callee is all-`MustWrite`, and
any-`MayWrite` remains only where a possibly empty callee-owned domain can
leave the outputs unwritten (Step 7). The split rows 5c, 6, 6b, 8b, 35d and
36d then cut over in Step 4 whenever their arguments are `MustYield`, and
print row 29b needs no validity variant. The routing cells below still
record the split as the Step 1 inventory found it; the prerequisites and
missing fixtures in the notes follow #123.

RHS flags compose: one RHS can be conditional, checked, ranged, collector, and
a call at once (`tests/math/func.spt` carries all six across its statements).
Only reachable combinations are listed; rectangles are collapsed where routing,
disposition, and cutover step are identical across a range of values.

Print has **no gate axis** today: `ast.PrintStatement` carries only an expression, so
its conditionality comes entirely from cond-expressions inside its arguments.
A gated print (`c > 5 a, b`) does not parse today and is planned after
the PIR cutover (plan §9); it gets its own axis value and rows when it lands.

**Domain-role note.** `LoopInside` is the callee's flag, and the call site owns
the loop when it is *false*: `compileCallExpression` selects
`compileDirectCallWithRanges`/`compileIndirectCallWithRanges` under
`!info.LoopInside && len(info.Ranges) > 0`
([compiler.go:3213](../compiler/compiler.go#L3213) for the direct-return ABI,
[:3222](../compiler/compiler.go#L3222) for the indirect one).
`LoopInside=true` — callee-owned iteration — lowers through `compileCallInner`
**only for direct returns**; indirect and multi-output callees use
destination-seeded staged outputs instead.

Print never delegates argument iteration to a callee: the solver forces the
synthetic print call's `LoopInside` false. That is separate from a print
*inside* a function body, which is function-owned whenever a Range parameter
drives that body.

## 2. Reachable combinations

Rows are grouped by statement form, and each group has two parts: a table of
the **routing axes** the capability router keys on (folded axes appear
inside Value kind), and a collapsible list giving each row's legacy route,
coverage, and helpers. Row numbers are stable
across both, and are not renumbered when a row is split — a letter suffix
(`5b`, `14i`) keeps existing references valid.

Disposition: **R** retain as-is, **S** simplify during migration, **D** delete
the behavior (needs its own PR). Coverage counts `.spt`/`.pt` files.

*Helpers* lists **notable PIR-removable orchestration helpers** a row uses and
is deliberately non-exhaustive: primitives that survive migration — call
lowering, loop and guard emission, storage — are omitted, and a helper can be
deleted only once its last row has migrated. The helper-to-release-step
inventory is plan §16 Step 9 (9a statement-only, 9b orchestration); read the
two together rather than treating any single row as a deletion trigger.

### Assignment statements

| # | Gate | RHS flags | Value kind | Target | Domain role | Callee effect | Disp | Step |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | none | ordinary | scalar | local | — | — | R | 3 |
| 2 | none | ordinary | heap | local | — | — | R | 4 |
| 2b | none | ordinary | struct field read | local | — | — | R | 4 |
| 2c | none | ordinary | heap (block-layout array literal) | local | — | — | R | 4 |
| 2d | none | checked (cells) | heap (array literal, either layout) | local, function output | — (no domain) | — | S | 8 |
| 3 | none | ordinary | multi-output | local | — | — | R | 4 |
| 4 | none | ordinary (swap, dup source) | heap | local | — | — | R | 4 |
| 5 | none | ordinary | scalar, Range descriptor | blank (`_`) | — | — | R (sink shipped, §4) | 3 |
| 5b | none | ordinary | heap | blank (`_`) | — | — | R (sink shipped, §4) | 4 |
| 5c | none | call | scalar, heap, multi-output | blank (`_`) | — | split: all-`MustWrite` outputs and `MustYield` arguments → 4, otherwise → 6 | R (sink shipped, §4) | 4 (all-`MustWrite`) / 6 (any-`MayWrite`) |
| 5d | none | checked | scalar, heap | blank (`_`) | — | — | R (sink shipped, §4) | 5 |
| 5e | scalar | ordinary, call | scalar, heap, multi-output | blank (`_`) | — | both | R (sink shipped, §4) | 6 |
| 5f | none | call, ranged | scalar, heap, multi-output | blank (`_`) | RHS-local | all-`MustWrite` | R (sink shipped, §4) | 7 |
| 5h | none | ranged | scalar, heap | blank (`_`) | RHS-local | — | R (sink shipped, §4) | 7 |
| 5g | ranged | ordinary, call | scalar, heap | blank (`_`) | shared gate | both | R (sink shipped, §4) | 7 |
| 6 | none | call | scalar (direct return) | local | — | split: all-`MustWrite` outputs and `MustYield` arguments → 4, otherwise → 6 | R | 4, 6 |
| 6b | none | call | heap, multi-output (indirect return) | local | — | split: all-`MustWrite` outputs and `MustYield` arguments → 4, otherwise → 6 | R | 4, 6 |
| 6c | none | call, conditional or checked (unresolved argument) | any call value kind | any call target | — | both | **S (checks-first argument evaluation, plan §3; cross-cutting override of every call row)** | 6 |
| 7 | none | checked | scalar, heap | local | — | — | R | 5 |
| 7b | none | checked, conditional (fallback) | scalar, heap | local, blank (`_`), function output | — | — | R | 5 |
| 7c | none | checked, conditional (fallback, propagated) | scalar, multi-output | local | — | both (call form) | **S (decided; semantics doc)** | 6 |
| 7e | none | checked, conditional (fallback), ranged | scalar | local | RHS-local | — | **S (decided; semantics doc)** | 7 |
| 7f | none | checked, conditional (fallback), collector | scalar | local | collector-local | — | **S (decided; semantics doc)** | 8 |
| 8 | none | ordinary | Range descriptor | local | — (no domain) | — | R | 3 |
| 8b | none | call | Range descriptor | local | — | rejected at the definition: a function cannot return a range (#146) | — | — |
| 9 | none | ranged | scalar, self-ref | local | RHS-local | — | R | 7 |
| 10 | none | ranged, checked | scalar | local | RHS-local | — | S | 7, fast path 10 |
| 11 | none | collector, ranged | scalar, heap | local | collector-local | — | S | 8 |
| 11b | none | collector, call, ranged, conditional, checked | scalar | local | collector-local | both; any-`MayWrite` also needs Step 6 — cutover stays 8 | S | 8 |
| 12 | none | call, ranged | scalar, heap, multi-output | local | call-site loop (`LoopInside=false`) | both; any-`MayWrite` also needs Step 6 call-result — cutover stays 7 | S | 7 |
| 13 | none | call, ranged | scalar, heap, multi-output | local | callee-owned (`LoopInside=true`) | both; any-`MayWrite` also needs Step 6 — cutover stays 7 | R | 7 |
| 14 | none | ordinary | scalar (direct return) | function output | — | — | R | 4 |
| 14i | none | ordinary | heap, multi-output (indirect return) | function output | — | — | R | 4 |
| 14a | scalar | ordinary, call | scalar, heap, multi-output | function output | — | both | R | 6 |
| 14c | none | collector | heap | function output | collector-local | — | R | 8 |
| 14b | none/scalar | ordinary, checked | scalar, heap | function output | function-owned | — | R | 7 |
| 14e | none/scalar | ordinary, collector, checked | scalar, heap | function output | function-owned + collector-local | — | R | 8 |
| 14d | none | ordinary, checked, ranged | scalar | function output | RHS-local (in function) | — | R | 7 |
| 15 | scalar | ordinary | scalar, multi-output | local | — | — | S | 6 |
| 16 | scalar | ordinary, call | heap, multi-output | local | — | both (Step 6 either way) | S | 6 |
| 17 | scalar | ordinary | self-referential | local | — | — | S | 6 |
| 18 | scalar | collector | scalar, heap | local | collector-local | — | S | 8 |
| 19 | scalar/none | conditional | scalar | local | — | — | S | 6 |
| 20 | scalar/none | conditional | multi-output (slot-aligned) | local | — | — | S | 6 |
| 21 | scalar/none | conditional, checked | scalar, heap | local | — | — | S | 5, 6 |
| 22 | scalar/none | conditional, ranged (logical tree) | scalar | local | RHS-local | — | S | 7 |
| 23 | ranged | ordinary | scalar, self-ref | local | shared gate | — | S | 7 |
| 24 | ranged | collector | scalar, heap | local | shared gate + collector-local | — | S | 8 |
| 25 | ranged | conditional | scalar | local | shared gate | — | S | 7 |
| 26 | ranged | call | multi-output | local | shared gate | both; any-`MayWrite` also needs Step 6 — cutover stays 7 | S | 7 |
| 27 | ranged | call | heap | local | shared gate | both; any-`MayWrite` also needs Step 6 — cutover stays 7 | S | 7 |
| 28 | ranged | checked | scalar | local | shared gate (affine index) | — | S | 5, 7 |
| 31c | none | checked, ranged | scalar, heap | local | RHS-local | — | R | 5, 7 |
| 35b | none | ordinary | struct value copy | local | — | — | R | 4 |
| 35d | none | call | struct value | local | — | split: all-`MustWrite` outputs and `MustYield` arguments → 4, otherwise → 6 | R | 4, 6 |
| 36 | none | ordinary | table literal (plain cells) | local | — (no domain) | — | R | 4 |
| 36f | none | conditional, checked (cells) | table literal | local | — (no domain) | — | S | 6 (conditional), 8 (checked) |
| 36b | none | ordinary | table value copy | local | — | — | R | 4 |
| 36d | none | call | table value | local | — | split: all-`MustWrite` outputs and `MustYield` arguments → 4, otherwise → 6 | R | 4, 6 |
| 36g | none | ordinary | table column read | local | — | — | R | 4 |

<details><summary>Routes, coverage, and helpers</summary>

- **1** — `compileAssignments`. *Tests:* `arithmetic`, `op`, `unary`, `numeric_literals`, `zero_div`. *Helpers:* `compileAssignments`
- **2** — `compileAssignments` → `commitAssignments`; **now planned** at script root, and for a local of a function body without a range parameter, for ordinary expressions (string literals including multiline ones, concatenations, inline array literals, binding reads); block-layout literals are rows 2c and 36. *Tests:* `mem/mem.spt` (incl. widened bindings and copies and resets of typed empty arrays), `str`, `multiline_str`, `array_concat`, `cond_copy`; goldens `TestPlanGoldenStaticIntoHeap`, `TestPlanGoldenArrays`, `TestPlanGoldenEffectiveStorage`, `TestPlanGoldenMultilineString` in `compiler/pir_test.go`. *Helpers:* `commitAssignments`
- **2b** — `compileDotExpression` extracts the field, then ordinary assignment; **now planned** (a struct field is a constant, so the outcome is unmanaged). A field or column read whose receiver is a widened binding stays legacy. No test reaches that rule now: typed empties (#119) removed the header-only table that widened a receiver, and `mem/mem.spt`'s `takenTable.Value` plans (`TestPlanGoldenTypedEmptyTableReceiver`). *Tests:* `struct/struct.spt` (`copiedName = p.name`); golden `TestPlanGoldenStructAndTable`
- **2c** — a headerless block-layout array literal (rank-2 rows on their own lines): `compileArrayExpression` → `compileArray`, ordinary assignment; **now planned** (an owned outcome; the eval operand is the source spelling with each line break escaped, plan §12). A literal with a ranged, conditional or checked cell stays legacy as a whole. *Tests:* `array/array.spt` (`oneRowMatrix`, `rank3`, `stringMatrix`); router `TestPlanRouterRejections` (`m`)
- **2d** — a literal without ranges whose cell holds an index read: `compileArrayLiteralCell` gives the cell a bounds guard of its own, so a failed read zero-fills the cell and the statement always commits (`cells = [arr[9] + 1]` gives `[0]`; the solver types the literal as always yielding). Stays legacy as a whole in Step 5 (decided 2026-11-13): the zero-fill is a collector closing policy, planned for Step 8 with the collector nodes, and the validator rejects a plan whose eval holds an access in a cell. *Tests:* `array/oob_skip` (`tupleArr`, `cellPlus`, `loneFill`), `array/array.spt` (`stackedRowOOB`, `nestedRowOOB`); router `TestPlanRouterRejections` (`zc`). *Helpers:* `compileArrayLiteralCell`
- **3** — `compileAssignments`, arity via `newExprAssign`; **now planned**: one eval carries a slot per output, and each commit mapping names its outcome and slot (`%t0#1`), so the targets after a multi-output expression are found by the recorded mapping, never by position. *Tests:* `partial_returns` (`x, y, z = FOuter(a, GNested(b, c)), 2 * i`), `math/div`, `mem/mem.spt`; golden `TestPlanGoldenCalls`. *Helpers:* `exprAssign` machinery
- **4** — `commitAssignments` copy/move marking; **now planned**: `pir.Elaborate` promotes a borrow of a whole value to transfer when its owner is replaced in the group and copies every later borrow of that owner, and copies a borrow of a part of a value, such as a string element's, even where the group replaces its owner (Step 6 tenth slice). *Tests:* `mem/mem.spt:64,78`, `mem/mem_str` (an element of the array its statement replaces); goldens `TestPlanGoldenHeapSwap`, `TestPlanGoldenDuplicateSource`, `TestPlanGoldenReplaceAndDiscard`, `TestPlanGoldenSwapBesideElement`; `pir`'s `TestElaborateCopiesElementOfReplacedArray`. *Helpers:* `markCopyRequirements`, `freeExprOldValues`, `deepCopyIfNeeded`
- **5** — per-slot sink: never bound, never typed (`isDiscard`), CFG-exempt. *Tests:* `discard`; the bare Range-descriptor discard is pinned by `TestPlanGoldenRangeDiscard` in `compiler/pir_test.go`
- **5b** — per-slot sink; a discarded temporary is dropped (`drop`), a discarded named value stays borrowed; **now planned** for ordinary heap expressions: the derived `drop %tN` appears in expanded PIR. *Tests:* `discard`; golden `TestPlanGoldenReplaceAndDiscard`
- **5c** — discarded call outputs keep their yield/write validity for cleanup, and the whole-call rule holds even when every output is discarded; **now planned** when every argument is an ordinary expression: a discarded owned output shows its derived `drop %tN#slot`. The Step 1 inventory sent any-`MayWrite` calls to Step 6; after #123 no non-ranged callee may skip a write, so the only deferral left here is a call whose argument can fail, in Step 6. A possibly empty callee-owned domain is a ranged call, handled in Step 7 (row 5f). *Tests:* `discard`: all-`MustWrite` multi-output, both scalar (`FOuter`) and heap (`twoStr`); a heap callee that starts from a default and overrides it under a gate (`maybeStr`, both paths); a direct-return callee that prints, so the discarded call is seen to run (`announce`); golden `TestPlanGoldenCalls`. *Missing:* a discarded call whose argument can fail, such as `_ = mkTag(arr[9])`
- **5d** — a blank needs no seed on the skip path, so `ensureSeededDest` leaves it unbound. **Now planned**: the mapping to `_` carries no skip policy, and an owned outcome is released whether or not it yielded (`drop %t0`). *Tests:* `discard` (failed and admitted, scalar and heap element); golden `TestPlanGoldenCheckedReads`. *Helpers:* `commitAssignmentsPerExpr`
- **5e** — `commitConditionalOutputs` frees the blank's temp instead of binding it, on both the admitted and skipped paths. **Now planned** under a gate of one comparison or an `&&` of comparisons (row 15): the mapping to `_` carries no skip policy, and an owned outcome is released where the gate admitted its eval (`drop %t1`); golden `TestPlanGoldenGates`. *Tests:* `discard`: all-`MustWrite` heap multi-output call (`twoStr`), gate admitting and rejecting. *Missing:* scalar-valued and ordinary-RHS gated blanks; a gated call to a callee that starts from a default, the #123 form of a conditional callee. *Helpers:* `compileCondStatement`
- **5f** — `bindRangedTempOutputs` skips blanks, so ranged staging leaves no transient binding; the discarded value is released per iteration. *Tests:* `discard`: `_ = mkTag(i)` (single output), `_, _ = twoStr(mkTag(i), "z")` (multi-output). *Missing:* both fixtures are heap-valued, so the all-`MustWrite` scalar ranged call is uncovered, as is a call over a possibly empty range with its outputs discarded. *Helpers:* `compileAssignments`
- **5h** — a ranged blank whose RHS is not a call, so the value comes from the expression loop nest rather than staged call outputs. *Missing:* **uncovered**: ordinary ranged blank such as `_ = i + 1`. *Helpers:* `compileAssignments`
- **5g** — as 5f under a ranged gate: a rejected point produces no value to discard. *Missing:* **uncovered**: blank under a ranged gate. *Helpers:* `compileCondRangedStatement`
- **6** — `compileCallExpression` → `compileCallInner`; **now planned** when every argument is an ordinary expression: the call stays inside its `eval`, alone or under operators, and a direct return is an unmanaged outcome. *Tests:* `math/rec.spt`, `math/div`, `alias_input/self_alias.spt` (`a = Twice(a)`); golden `TestPlanGoldenCalls`
- **6b** — output slots that start at zero, since the callee has no range parameter (#69), via `callIntoStagedOutputs`; **now planned** when every argument is an ordinary expression: each output is a slot of one eval, owned when its type holds heap state, and the plan's commit writes its target after the call, so an argument naming a target reads the value from before the statement. *Tests:* `const_args/*`, `output_refinement`, `mem/mem.spt`, `alias_input/self_alias.spt`; golden `TestPlanGoldenCalls`
- **6c** — an argument whose conditional or checked failure remains unresolved makes the invocation `MayYield` (call-merge, plan §9) regardless of callee effect, so the whole call defers to Step 6 even when every output is `MustWrite`; this overrides every call row above — 5c, 6, 6b, 8b, 35d, 36d, and the function-output and ranged call rows — whatever the target or value kind. An inner fallback that resolves every failure leaves the argument `MustYield` and outside this row. Today `compileCondOperands` evaluates the extracted conditions first and the sibling arguments only on the success branch, so `r = Pair(Loud(a), c > 5)` never runs `Loud`; plan §3 keeps that order, which already stops at the first failed check (`a, b = Pair(1 > 2, Loud(7) > 0)` calls no `Loud`), and makes a checked argument a check too. Legacy lowering borrows a string element passed as an argument, but copies a row outside a loop whose range is known to fit; once planned, the read borrows either (plan §8). *Missing:* **uncovered** — regressions `F(sideEffect(), failingArg)` and `F(failingArg, sideEffect())`, neither of which runs the side effect, land with Step 6. *Helpers:* `compileCondOperands`
- **7** — `compileExprAssigns` bounds bit → `commitAssignmentsPerExpr`. **Now planned**, at script root and in a body without a range parameter, for a read outside a literal cell and a call argument: the eval carries `[on-oob=skip]`, each mapping `[on-skip=keep]` or `[on-skip=zero]`, and the lowerer emits the guard from the plan (plan §16 Step 5). A read of a named array's string element or row borrows it, and its mapping copies it (Step 6 tenth slice). Since Step 6's eighth slice a read below an operator plans as a checked eval of its own that runs first (plan §3), so neither `y = Loud(1) + arr[oob]` nor `y = arr[oob] + Loud(1)` calls `Loud`. A literal with a read in a cell stays legacy as a whole (row 2d). *Tests:* `array/oob_skip` (incl. a direct and an indirect function output, `ElemOr`), `mem/leak/oob_paths` (incl. a swap and a copy beside a failed read); `cond/value_cond_expr` (`PosNotYet`, `PosValueRead`: a call before and after a failed read); goldens `TestPlanGoldenCheckedReads`, router `TestPlanRouterRejections` (`z`, `zc`, `dz`). *Helpers:* `commitAssignmentsPerExpr`
- **7b** — the solver's rule for every node that is only tested (Step 6 sixth slice; the fallback's own rule before it) lets an index read without a range fail the left side of `\|\|` wherever a condition could — alone, wrapped in an operator or a call, or as the last alternative of the `\|\|` before it. **Now planned**, at script root and in a body without a range parameter, when the `\|\|` is the whole of an assignment's value, its gate, or a side of an `&&` that plans, and each side yields one slot: one `first` for the chain, each side taking its kind from itself — a comparison is a `check`, a value-position `&&` is a `last` that binds no outcome, and any other side is an `eval` — a read in a side with a fallback after it carrying `[on-oob=fallback]` wherever it sits in that side (plan §16 Step 5, Step 6 fourth and fifth slices), as an eval of its own below another node's operators since the eighth slice. A side's read of a named array's string element or row borrows it, and the commit copies it where that side yields (Step 6 tenth slice). A named binding carries `[on-skip=keep]` or `[on-skip=zero]` when the statement's gate can reject or the mapped value as a whole can skip, and a discard carries neither: `x = arr[9] \|\| 8` carries none, `x = n > 0 && (n > 1 \|\| 8)` carries one because the `&&` can skip, and `x = (n > 0 && (arr[9] \|\| 8)) \|\| 42` carries none again, its last fallback always yielding. Under an operator that makes a number, as in `x = (arr[9] \|\| -1) + 100`, the `\|\|` plans as one of the eval's selections (Step 6 eleventh slice). In a print, a cell or a call argument, or under an operator that makes a string or an array, the same spelling is legal and stays on legacy lowering, which folds the read's bounds bit into its lane's condition. An assignment whose side holds its read in a call argument stays on legacy lowering too (row 7c). *Tests:* `array/oob_fallback` (planned forms, `Operator` among them, and one block for each legacy position), `cond/logical_ops` (`FirstLastRanAndFailed`: an `&&` side whose final comparison ran and then failed releases what it built; `FirstLastFallbackTested`: an owned comparison inside an `&&` that is a fallback side is only tested; `FirstLastDiscarded`: a discarded first whose `&&` side built a string frees it on the path that built it; `BorrowedCheckOob`, `BorrowedCheckFail` and `BorrowedCheckPass`: a check of a borrowed element releases nothing on any path, and the commit copies once); goldens `TestPlanGoldenFallbacks`, `TestPlanGoldenFirstConditions`, `TestPlanRouterRejections` (`fx`, `fa`, `fo`, `fq`, `fg`, `fl`, `fh` and `fk` plan; `hf` does not), `TestPlanFirstReleasesLastSideWhereItRan`; solver `TestReadAsCondition`. *Helpers:* condLHS spine (legacy positions)
- **7c** — comparison- and call-propagated fallback: `arr[oob] > 0 \|\| -1`, `Id(arr[oob]) \|\| -1` — the failure travels through a propagator before the resolver. The comparison form is **now planned** as row 7b's `check` side, whose read carries `[on-oob=fallback]`, so the fallback resolves the read inside the comparison. The call form is legal since Step 5's second slice, on legacy lowering, where a call whose argument read fails does not run (`array/oob_fallback`, `Wrapped`); a call stays legacy wherever its argument can fail (row 6c). *Tests:* golden `TestPlanGoldenFirstConditions` (`d`, `g`). *Missing:* regressions for the call form when implemented. *Helpers:* condLHS spine
- **7e** — ranged checked fallback: the fallback resolves per iteration inside the loop nest. **Rejected today** where only a ranged read can fail the left side of `\|\|`, bare or wrapped, and so where only a format width in it names the range, as in `Make("-n%(-k)d")[0] \|\| 8` (which `master` accepted): it fails "logical OR in value position requires a conditional left operand" (`TestReadAsCondition`), because legacy lowering finds no condition to fold for a ranged read on its own. Beside a read without a range or a condition, a ranged read already falls back per iteration on legacy lowering (`array/oob_fallback`, `RangedBeside`), and a read without a range falls back in a statement that iterates elsewhere (`Ranged`). *Missing:* regressions when implemented. *Helpers:* condLHS spine, ranged staging
- **7f** — collector-cell fallback: in `[arr[oob] \|\| -1]` the `\|\|` resolves before the cell's zero-fill. Legal since Step 5's second slice for a read without a range, on legacy lowering. *Tests:* `array/oob_fallback` (`Cell`). *Missing:* a ranged read in the cell (row 7e). *Helpers:* collector rewrite, condLHS spine
- **8** — plain value copy; the solver clears `Ranges`/`HasRanges`, so this is not an active ranged RHS. *Tests:* `range_finalize:2-21` (literal, identifier copy, empty, reassign), `compiler/solver_test.go`. *Helpers:* `compileAssignments`
- **8b** — no longer arises: a function cannot return a range (#146), so an output assigned one is rejected at its definition. A function returns the bounds instead (`range_finalize`'s `rangeBounds`, `mem/gate_heap`'s `mkBounds`), and the caller's range literal is row 8. *Tests:* `TestFunctionsCannotReturnRanges`
- **9** — `compileAssignments` → expression loop nest (passes nil conditions). *Tests:* `math/range_expr`, `math/range.spt`, `range_shadow.spt`, `cond/domain_activation`. *Helpers:* `compileAssignments`, `withCollectorPreparedLoopNest`, `compileCondOperands`
- **10** — as #9 + `withLoopNestVersioned` affine probe. *Tests:* `array/affine_bounds_stmt`, `math/affine_bounds_expr`. *Helpers:* affine decision helpers
- **11** — `compileArrayExpression` → `compileArray` → `withCollectorDomain`. *Tests:* `range`, `array/array_capture`, `mem/gate_heap`. *Helpers:* collector rewrite
- **11b** — a call inside a collector cell, its arguments possibly conditional/checked/ranged. *Tests:* `math/func.spt:58-69` (`[Square(arr[1:3] > 3)]`, `[Square(arrSelf[1:4])]`). *Missing:* a callee in a collector that starts from a default and overwrites it conditionally, the #123 form of a conditional callee; every cited call is `Square`. Add a direct-return and an indirect-return one when this rectangle migrates. *Helpers:* collector rewrite, condLHS spine
- **12** — `compileDirectCallWithRanges` / `compileIndirectCallWithRanges`. *Tests:* `math/func_range`, `math/func_array_range`, `math/func_nested_range` (calls with collector arguments), `mem/mem_alias_refine.spt`. *Helpers:* `compileAssignments`, `compileCondExprValue`, `withCollectorPreparedLoopNest`
- **13** — callee body iterates: `compileCallInner` for direct returns, destination-seeded staged outputs for indirect and multi-output. *Tests:* `math/acc.spt`, `math/acc_desc`, `array/array_range.spt:89-96` (heap via indirect ABI)
- **14** — ordinary function-body statement; a direct `I64`/`F64` output is an SSA value with **no** runtime write flag. **Now planned** in a body without a range parameter: the target is an `output` target and takes a plain store. *Tests:* `math/acc.pt`; golden `TestPlanGoldenFunctionOutputs`
- **14i** — ordinary function-body statement; a commit writes only the indirect output: a range-bearing function sets its write markers once per executed iteration, and no other function has any (#69). **Now planned** in a body without a range parameter: the `output` target takes its outcome by a local's transfer rules and releases the value its slot held. *Tests:* `mem/mem_alias_refine.pt`, `mem/mem.pt`; golden `TestPlanGoldenFunctionOutputs`
- **14a** — gated function-body statement after a default: under #123 a body writes its output first and overrides it under the gate (`IsEven`/`IsOdd` start from their base values), so the gate no longer weakens the boundary. **Now planned** under a gate of one comparison or an `&&` of comparisons (row 15): the output keeps what it held where the gate rejects (`TestPlanGoldenFunctionOutputs`, `Pick`). *Tests:* `math/math.pt`, `math/rec.pt`, `mem/mem_cmp_lhs.pt`. *Helpers:* `compileCondStatement`
- **14c** — a body-local collector domain, i.e. a collector driven by a range created inside the body rather than by a parameter. *Missing:* **uncovered**: `cache_reuse.pt` uses fixed literals, `array_scalar_assign.pt` is parameter-driven (row 14b). *Helpers:* collector rewrite
- **14b** — body driven by a `Range`/`ArrayRange` **parameter**, whose domain wraps the whole body and may execute zero times — this is what weakens the output to `MayWrite` at the boundary. The router does not run on such a body, so every statement in it stays legacy (`TestPlanGoldenFunctionOutputs`, `Sum` called with a range). *Tests:* `array/array_range.pt`
- **14e** — as 14b with an inner collector: `ArraySetAdd(1:4)` runs a function-owned outer domain around a collector-local `[0:i]`, so full cutover needs collectors. *Tests:* `array/array_scalar_assign.pt` (`ArraySetAdd`), `array/array_func.pt`. *Helpers:* collector rewrite
- **14d** — a range created **inside** the body drives one statement, which may then run no iteration. Under #123 the output needs a default before that statement, or the statement writes a local first: `UpperTriRowTail` assigns `t = a[i * n + j]` under `j = (i + 1):n`, then `res = t`, and `DoubleLast` starts from `prev` before a range from a call. *Tests:* `math/dependent_range.pt`
- **15** — `compileCondStatement`. **Now planned**, at script root and in a body without a range parameter, when the gate is one comparison of one scalar slot whose operands are expressions an eval admits, or an `&&` of such comparisons: a comparison is a `check`, an `&&` of them is one `last` whose sides they are, a `gate` takes that outcome and holds the statement's values in its region, and each binding carries `[on-skip=keep]` or `[on-skip=zero]` (plan §16 Step 6). A read in an operand plans as an eval of its own carrying `[on-oob=skip]`, just before the check (Step 6 eighth slice). A gate that is an `||` plans as one `first` the gate takes, each side taking its own kind, and an `||` among a gate's conjuncts is a `first` that binds no outcome (Step 6 fifth slice); every node of the condition is only tested, so what it built is released once it ran. A gate that is an index read an eval admits, or that has one among its conjuncts, plans that read as an `eval` the gate or its `last` only tests, which yields where the index is in bounds and carries `[on-oob=skip]` (Step 6 sixth slice). A gate whose condition has several slots plans too, admitting where every slot yielded, and in its `&&` list a side of several slots before a `next` ends with an `all`, while an `&&` inside its `||` pairs slots (Step 6 seventh slice); a comparison with an `||` or an `&&` below its operand's operators plans as a check with a selection for each `||`, for each side an `&&` tests that is a selection itself, and for each read in any other such side, just before it in the region the gate takes the last node of, the rest of such a side and the `&&`'s final side, which stands in its place, running as the check's own work (Step 6 seventh slice, third part; ninth slice). A gate that is a chain, or that holds a condition under an operator or in an index, plans with a selection for each condition it holds, as `x = a > n > -1 9` and `x = d[n > 0] 9` do (Step 6 eleventh slice). A gate that is a bare range or array-selection driver stays legacy, and so does a gate over a value that does not plan; a mask is no gate, since the solver rejects an array as a statement condition. A target the statement introduces is named only after its values have run, so a marker that spells it stays text (`str`, `own markers`). *Tests:* `assign`, `initialize`, `zero_val`, `partial_returns`, `array/oob_skip` (`CondOOBSkips`: a failed read rejects the gate though its zero would pass the comparison), `cond/logical_ops` (`ReadGate`: a read gate admits an in-bounds zero and keeps old past the end, and a string read borrows its element, so it builds nothing to release (Step 6 tenth slice); `ReadConjunct`: a read before or after a comparison among the conjuncts, of another type than the final one; `GatePairsInOr`: an `&&` inside a gate's `||` fills its slots apart; `TestedOrGate`: a gate's `||` whose sides differ in type keeps old where neither yields; `TestedOrOneSlotSide`: a side of one slot gates both slots of a gate's `||` of two, and so does the final side of one slot of an `&&` in it), `cond/value_cond_expr` (`GateRepeatsHeapCheck`: a gate's `||` gates both slots on a string check of one slot and releases its string once, under the leak check), `cond/logical_ops` (`NamedGate`: the gate takes the comparison after its `||` selection, which yields where the comparison fails); goldens `TestPlanGoldenGates`, `TestPlanGoldenLasts`, `TestPlanGoldenNestedSelections`, `TestPlanGoldenReadConditions`, `TestPlanGoldenSlots`, `TestPlanGoldenSelections`, `TestPlanGoldenOperatorConditions`, router `TestPlanRouterRejections` (`g`, `ga`, `gc`, `fg`, `fh`, `rg`, `gp, gs` and `gm` plan). *Helpers:* `compileCondStatement`
- **16** — `compileCondStatement` + `prePromoteConditionalCallArgs`. **Now planned** under a gate of one comparison or an `&&` of comparisons (row 15): a heap value takes its ordinary transfer in the gate's region, the two mappings of a swap still move together, and what a check built is released (`drop %t0`), before the region runs (`TestPlanGateReleasesCheckFirst`); `mem/mem_cmp_lhs` (`BuiltLeft`, `BuiltRight`) pins both operands under the leak check. *Tests:* `cond_copy`, `mem/mem_str.spt`, `math/math.pt`. *Helpers:* staging family
- **17** — `compileCondStatement` + `aliasCondDests`. **Now planned** under a gate of one comparison or an `&&` of comparisons (row 15): the check and the value read the target before the commit replaces it, so no alias is needed. *Tests:* `tests/cond/expr_forms`. *Helpers:* `aliasCondDests`
- **18** — `compileCondStatement` → ordinary collector inside the IF block. *Tests:* `mem/cache_reuse/cache_reuse.pt`. *Missing:* scalar-gated heap collector. *Helpers:* collector rewrite
- **19** — `compileCondExprStatement` → `compileCondExprValue`. **Now planned** for a value that is one comparison of one scalar slot whose operands are expressions an eval admits, or an `&&` of such comparisons whose final side may instead be an expression of one slot an eval admits (plan §16 Step 6): a comparison is a `check`, whose left operand the binding takes where it holds, and an `&&` is a `last`, whose checks before the final side are only tested and whose final side, an eval or a check, supplies the value; the binding carries `[on-skip=keep]` or `[on-skip=zero]`, a borrow under either takes no other binding's old value, and what a failed check built is released (`drop %t0 [on-skip]`). A `||` with a condition for a side plans as one `first` whose sides take their own kinds, a comparison as a `check` and an `&&` as a `last` that binds no outcome (Step 6 fourth slice, row 7b). A `||` as a side of an `&&` plans as a `first` that binds no outcome, only tested before the final side and supplying the value from any of its sides as the final one (Step 6 fifth slice). An index read an eval admits before the final side, in a side of one slot, plans as an `eval` that is only tested, of any type, yielding where its index is in bounds, and so does one that ends an `||` that is such a side (Step 6 sixth slice); a side of several slots plans with Step 6's seventh slice (row 20). A comparison with an `||` or an `&&` below its operand's operators plans as a check with a selection for each `||`, a first, for each side an `&&` tests that is a selection itself, and for each read in any other such side, each just before it in its region, which runs for the slots the ones before it yielded, the check's own work running only where all of them yielded: the rest of such a side, the `&&`'s final side, which stands in its place, and each `||` that cannot fail, where its operand spells it (Step 6 seventh slice, third part; ninth slice). A comparison inside another one's operand is a selection too, so a chain plans, and so does a condition under an operator that makes a number, in an index or in a range's bound: the eval holds it as a check does (Step 6 eleventh slice). A condition that supplies a heap value to an operator or a comparison, and a node that holds both a condition and a heap value, stay legacy, while a node's read selections may hold one (Step 6 eighth slice); a condition in a cell or in a call argument stays legacy too. Goldens `TestPlanGoldenLasts`, `TestPlanGoldenCheckValues`, `TestPlanGoldenNestedSelections`, `TestPlanGoldenReadConditions`, `TestPlanGoldenSelections`, `TestPlanGoldenOperatorConditions`; lowering `TestPlanChecksShareOneBranchIR` and `TestPlanAndValueOwnPathIR`; router `TestPlanRouterRejections` (`la`, `ln`, `lb`, `lc`, `y`, `fl`, `fk`, `nn` and `ra` plan, and `ld, le` and `rm, rn`, of several slots (row 20); `nh`, `no`, `na`, `nb`, `nl`, `hv`, `hc` and `hs` do not); `cond/logical_ops` (`AndReadInBounds`: a read in the final side that is in bounds yields; `AndHeapReadFails`: a read in the final side runs before the string work around it, so past the end it builds nothing and the destination keeps old, under the leak check; `AndEndsInCheck`: an `&&` that ends in a comparison yields its left operand, and keeps old where it fails; `NestedFirstSecondYields`: an `||` that ends an `&&` yields from its second side, so the fallback after the `&&` does not run; `TestedRead`: a read that ends an `&&` whose value is never used yields where its index exists, and a string read borrows its element, so nothing is left to release (Step 6 tenth slice); `ReadAndLeft`: a read before `&&` yields the right side where its index exists and keeps old past the end; `ReadPairAndLeft`: on legacy lowering, so does a read in a side of two slots, in each slot; `ReadEndsTestedOr`: a read that ends an `||` the `&&` only tests is its last alternative; `TestedOrAndLeft`: the sides of such an `||` may differ in type, a number falling back to a float or a string; `TestedOrSelection`: so may those of one an `&&` in a comparison's operand only tests; `PrintReadAnd`: in a print, on legacy lowering, a read past the end suppresses the line; `NamedSkipsWork`: a comparison's work, a call included, runs only where the side its `&&` tests yielded; `NamedReleasesTested`: what a selection only tests is released, under the leak check; `NamedBeforeRead`: since Step 6's eighth slice a read in a comparison's operand fails the comparison before the `||` selection beside it runs, so the `||` calls no `Loud`). *Tests:* `cond/value_cond_expr`, `cond/expr_forms`, `math/func.spt`. *Helpers:* `compileCondExprStatement`
- **20** — `compileCondExprStatement` → `compilePerSlotAssign`. **Now planned** (Step 6 seventh slice) for a value of several slots that is a comparison whose every slot is a scalar condition, or an `||` or `&&` of such sides, each operand an expression an eval admits: a check lists each slot's type, as a first or a last whose value is read does, a mapping takes one slot with `#N`, a side of one slot that pairs with several ends with an `align`, and each slot's work runs only where its context needs it, a call that builds a slot no one needed releasing it `[unneeded]` (plan §12, §16 Step 6). An `||` below a comparison's operand's operators plans as one of the check's selections, and an `&&` there splits, as for row 19 (Step 6 seventh slice, third part; ninth slice). An operator that makes numbers holds a condition the same way; its eval's slots then yield apart, so each lands on its own (Step 6 eleventh slice). `compilePerSlotAssign` keeps the shapes that stay legacy: a mask, a condition in a call argument or below the operators of a heap string or array value, a repeated side of one slot that supplies an owned value, and a comparison of several slots whose left operand is one owned slot. A read of part of a binding's value is borrowed, not owned, so a string element plans in either place, and a row or a column plans as a repeated side (Step 6 tenth slice; `logical_ops`' `RepeatedStrLeft` and `RepeatedStrFallback`). Goldens `TestPlanGoldenSlots` and `TestPlanGoldenSelections`; lowering `TestPlanSlotWorkRunsWhereNeeded`, `TestPlanReleasesUnneededSlotWhereItsNodeRanAlone` and `TestPlanStoresLandBySelect`; router `TestPlanRouterRejections` (`ld, le`, `fm, fn`, `rm, rn`, `bo, bp`, `vo, vp`, `wo, wp`, `wl, wm`, `wa, wb`, `wc, wd`, `op, oq` and `nc, nd` plan; `mk, ml`, `ro, rp`, `hl, hm` and `io, iz` do not); `cond/value_cond_expr` (`HeapTupleOr`, `HeapTupleOrDiscard`: the fallback's call releases the discarded slot it built for no slot; `HeapTupleOrCombine`: an operator over it builds one slot and releases both strings the call built; under the leak check) and `cond/logical_ops` (`NeedReadBeforeCall`: where a node runs for some slots, a read past the end still stops the call after it; `AlignedFirstOwnYield`: a first an align repeats decides its fallback by its own yield; `AlignedAndBeforeFallback`, `AlignedAndMixedWidths` and `AlignedAndSecondSlot`: an `&&` whose final side an align repeats tells the `||` around it, slot by slot, which slots it filled; `AlignedTransferAfter`: a side after an align over an `||` takes its own transfer, under the leak check; `NamedSlotSides`: each slot of an `||` selection takes its own side's value; `NamedOneSlotWhole`: an `||` selection of one slot is needed whole, so a fallback its first side made needless never runs; `NamedScalarSharedBySlots` and `NamedScalarFeedsSlots`: a string of one slot computed from an `||` selection is read by every slot and released once, under the leak check; `NeedThroughComparison`, `NeedComparisonOperands` and `NeedRepeatedInComparison` now plan); stop tests `in_bounds_read_after_a_needed_slot_divides` and its sum form (a needed slot still divides when the later read is in bounds; since Step 6's eighth slice an out-of-bounds one fails first, as `logical_ops`' `ChecksFirstDivideSkip` pins) and `named_scalar_divides_for_a_later_slot` (an operator of one slot over a check's selection runs for any slot that needs it). *Tests:* `cond/value_cond_expr`, `cond/logical_ops`, `numeric/divide_checked`. *Helpers:* `compilePerSlotAssign`
- **21** — `compileCondExprStatement` + bounds guard. **Now planned** where a value of row 19 holds an index read an eval admits, outside a call argument and a literal cell (row 7): the read plans as an eval of its own that carries `[on-oob=skip]` and runs before the check or the final eval that reads it (Step 6 eighth slice), so a failed read skips the outcome as a failed comparison does (`cond/value_cond_expr`'s `obF`, `numeric/divide`). A string read of a named array borrows its element, so a check that takes it as its bare left operand releases nothing on any path, and the commit copies it (Step 6 tenth slice). With `a = [1 2]`, `x = a[0] > 0` plans, and `x = Id(a[0]) > 0`, whose read sits in a call argument, stays legacy. *Tests:* `array/oob_skip`, `cond/logical_ops`, `cond/value_cond_expr`, `numeric/divide`. *Helpers:* condLHS spine
- **22** — `compileCondExprStatement` → `stageCondRangedExpr`. *Tests:* `cond/logical_ops:143,413`. *Helpers:* ranged staging
- **23** — `compileCondRangedStatement` → `stageCondRangedAssignments`. A selection by a bare range guards every iteration as well as driving it: its read tests whether each point exists and any condition in its array (#184), and a read among a ranged gate's conjuncts is such a guard too. *Tests:* `array/cond_accum` (`SelectionGuards`, `SelectionPastEnd`, `SelectionFromMissingRow`), `cond/condition_boundary`, `cond/logical_ops` (`RangedReadGate`). *Helpers:* `compileCondRangedStatement`
- **24** — `compileCondRangedStatement` → `newStatementArrayCollector`. *Tests:* `array/cond_accum`, `cond/domain_activation`. *Helpers:* `statementArrayCollector` trio
- **25** — `compileCondRangedIteration` → `compileCondExprValue`. *Tests:* `cond/value_cond_expr`, `array/array_expr`. *Helpers:* `compileCondExprValue`
- **26** — `compileCondRangedStatement` → `perSlotCommittable`. *Tests:* `cond/value_cond_expr:740`. *Helpers:* `perSlotCommittable`
- **27** — `compileCondRangedStatement` → stage temp. *Tests:* `mem/gate_heap`. *Helpers:* ranged staging
- **28** — ranged gate over an affine access. *Tests:* `array/cond_accum:416,420`. *Helpers:* affine decision helpers
- **31c** — per-RHS bounds bit inside the loop nest. *Tests:* `math/func_array_range_oob`, `mem/leak/oob_paths`. *Helpers:* `commitAssignmentsPerExpr`
- **35b** — ordinary assignment lowering; **now planned** (a struct value is unmanaged: its fields are constants). *Tests:* `struct/struct.spt` (`s2 = p`, whole-struct copy); golden `TestPlanGoldenStructAndTable`. *Helpers:* `compileAssignments`
- **35d** — call lowering; **now planned** (a struct output is an unmanaged slot, like the struct copy of row 35b). *Tests:* `struct/struct.spt` (`copied, copiedTag = Copy(p)`); golden `TestPlanGoldenCalls`
- **36** — `compileArrayExpression` → `compileTable`, cells via `compileArrayLiteralCell`; ranged cells are rejected. **Now planned** like row 2c: an owned outcome whose operand is the source spelling with each line break escaped (plan §12). *Tests:* `array/array.spt`, `array/array_func.spt`; golden `TestPlanGoldenStructAndTable` (`scores`). *Missing:* table in the leak suite
- **36f** — as row 36, but a conditional or checked cell routes through `compileCondExprValue`. A checked cell follows row 2d, so it is planned for Step 8, not Step 5. *Missing:* **uncovered**: conditional and checked table cells. *Helpers:* `compileCondExprValue`
- **36b** — ordinary assignment lowering; **now planned** (a table read is a borrow that copies). *Tests:* `array/array.spt` (`savedScores = scores`); golden `TestPlanGoldenStructAndTable`. *Helpers:* `compileAssignments`
- **36d** — call lowering; **now planned** (a table output is an owned slot that moves into its target). *Tests:* `array/array_func.*`, including a callee that starts from its input and resets it under a gate (`ResetTable(conditionalTable, -1)` keeps, `ResetTable(conditionalTable, 1)` writes)
- **36g** — `compileDotExpression` yields the column array, then ordinary assignment; **now planned for an unwidened receiver** (the column is borrowed from its table, and the mapping copies it; Step 6 tenth slice). A widened receiver — a table binding whose effective schema differs from its solved type — stays legacy, since the column is lowered by the effective schema. No test reaches that rule now: typed empties (#119) removed the header-only table that produced one, and a copy of a typed empty table plans (`TestPlanGoldenTypedEmptyTableReceiver`; `mem/mem.spt` `takenTable.Value`). *Tests:* `array/array.spt:137` (`scoreColumn = scores.Score`); golden `TestPlanGoldenStructAndTable`. *Helpers:* `compileAssignments`

</details>

### Print statements

| # | Gate | RHS flags | Value kind | Target | Domain role | Callee effect | Disp | Step |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 7d | — | checked, conditional (fallback) | scalar, heap | none | — | — | **S (decided; semantics doc)** | 6 |
| 29 | — | ordinary | scalar, heap | none | — | — | S | 4 |
| 29b | — | call | scalar (direct return) | none | — | all-`MustWrite` after #123; no validity variant | R | 4 (ordinary arguments) / 6 (an argument that can fail) |
| 29c | — | call | heap, multi-output (indirect return) | none | — | both; a range-bearing callee's indirect outputs carry write markers, and every other callee writes them all (#69) — no variant needed | R | 4 (ordinary arguments) / 6 (an argument that can fail) |
| 30 | — | conditional | scalar, heap | none | — | — | **S (suppression outcome retained; checks now stop at the first failure, §5)** | 6 |
| 31 | — | checked | scalar | none | — | — | **S (behavior changes, §5)** | 5, 6 |
| 31b | — | checked, ranged | scalar, heap | none | call-site loop | — | **S (behavior changes, §5)** | 5, 6, 8 |
| 32 | — | ranged | scalar | none | call-site loop | — | S | 8 |
| 33 | — | call, ranged | scalar (direct), heap, multi-output (indirect) | none | call-site loop | both; cutover stays 8 | R | 8 |
| 33b | — | ordinary | scalar | none | function-owned | — | R | 6 (inner print), 7 (function domain) |
| 34 | — | collector, ranged | scalar | none | collector-local | — | S | 8 |
| 35c | — | ordinary | struct field read | none | — | — | R | 4 |
| 35e | — | ordinary | whole struct value | none | — | — | R | 4 |
| 36c | — | ordinary | whole table | none | — | — | R | 4 |
| 36e | — | ordinary | table column read | none | — | — | R | 4 |

<details><summary>Routes, coverage, and helpers</summary>

- **7d** — print-position fallback: `arr[oob] \|\| -1, val1` emits `-1 val1` — the fallback resolves before the invocation boundary, letting the whole line print. *Missing:* regressions when implemented, incl. a heap-valued print fallback. *Helpers:* condLHS spine
- **29** — `compilePrintStatement` direct arm. **Now planned** as a `PrintPlan` at the script root and in a body without a range parameter: one `print` invocation closes `execute`, a string literal is its own operand (formatted in place, markers included), and it takes each owned slot. *Tests:* `helloworld`, `str`, `1.2-report`; golden `TestPlanGoldenPrints`. *Helpers:* `printAllExpressions`, `compilePrintStatement`
- **29b** — non-ranged direct call argument in print. A call that runs writes every output (#123), so no `{value, didWrite}` variant is needed. **Now planned** when every argument of the call is an ordinary expression; a call whose own argument can fail stays for Step 6. *Tests:* `math/print_func.spt:4` (`Square(3)`). *Missing:* a call argument whose own argument fails
- **29c** — non-ranged indirect call argument in print. **Now planned** under the same condition as 29b: every slot of the outcome prints, and the invocation takes each owned one. *Tests:* `str.spt` (`twoStr` printed directly); golden `TestPlanGoldenPrints`
- **30** — `compileCondOperands` ANDs every argument's conditions and gates the one `printAllExpressions` call. *Tests:* `mem/mem_cmp_lhs.spt`, `array/oob_print`. *Missing:* a side-effecting or owned-heap sibling of a failed conditional, which must not run or allocate (add with Step 6). *Helpers:* `compileCondOperands`
- **31** — no active bounds guard: prints the materialized zero today; Step 6 makes an unresolved OOB suppress the complete invocation and newline. Step 5's first slice leaves it legacy: the router admits no read in a print, and the validator rejects a print eval that may skip (`TestPlanGoldenCheckedReads`, `TestValidatePrint`). Legacy lowering borrows a string element it prints, but copies a row outside a loop whose range is known to fit; once planned, the read borrows either (plan §8). *Tests:* `array/oob_print`. *Missing:* a suppressed invocation whose arguments own heap temporaries (add with Step 6). *Helpers:* §5
- **31b** — `withCollectorPreparedLoopNest` around a checked access; zero per failed iteration today, no line for that iteration once this path migrates in Step 8. *Tests:* `array/oob_print`. *Missing:* heap-valued checked+ranged print. *Helpers:* `withCollectorPreparedLoopNest`
- **32** — `withCollectorPreparedLoopNest` wraps the print in the argument's loop nest. *Tests:* `print_range`, `math/range.spt`. *Helpers:* `withCollectorPreparedLoopNest`
- **33** — a ranged **call argument**; print never delegates its own argument iteration to a callee, since the solver forces the synthetic print call's `LoopInside` false. *Tests:* `math/print_func` (scalar direct only). *Missing:* heap and multi-output ranged calls in print — uncovered; same Step 6 (invocation gating) prerequisite as rows 29b/29c. *Helpers:* `withCollectorPreparedLoopNest`
- **33b** — a print statement **inside a function body** whose `Range` parameter drives the body; the print runs once per admitted point of the function-level domain. *Tests:* `math/range.pt` (`Triple`; both call sites are Range-driven), `math/acc_fmt.pt`
- **34** — `withCollectorPreparedLoopNest` + collector rewrite. *Tests:* `print_range`, `range`. *Helpers:* collector rewrite
- **35c** — print lowering + `compileDotExpression`. **Now planned** off an identifier that is not widened, as in an assignment. *Tests:* `struct/struct.spt`
- **35e** — print lowering. **Now planned**: the struct's formatter keeps its multi-line layout inside the one invocation. *Tests:* `struct/struct.spt:5-7`
- **36c** — print lowering. **Now planned** for a table read from a binding and for a table literal printed directly, an owned outcome the invocation releases once it is formatted. *Tests:* `array/array.spt` (the `"Zed"` table is printed directly)
- **36e** — print lowering + column access. **Now planned** off an identifier that is not widened. *Missing:* **uncovered**: printing one column

</details>

### Declarations

| # | Gate | RHS flags | Value kind | Target | Domain role | Callee effect | Disp | Step |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 35 | n/a | n/a | struct | `.pt` global constant | — | — | R | n/a |

<details><summary>Routes, coverage, and helpers</summary>

- **35** — `compileStructStatement` → `compileConstBinding`; not an executable statement, so outside statement PIR. *Tests:* `struct/struct.pt`

</details>

Whole `Struct` and `Table` values are current capabilities, lowered through
ordinary assignment, calls, and printing above. `compileTable` builds columnar
storage directly and never opens a collector domain, so tables are not a
Step 8 collector capability; ranged table cells are rejected today. Only
**field, index, column, and cell LHS targets** are future features (plan §18);
they add rows when their source feature lands and do not affect the migration
clock.

## 3. Coverage gaps closed in this step

| Row | Gap | Fixture |
| --- | --- | --- |
| 27 | Ranged gate whose value is a heap-returning call — the per-iteration free-before-overwrite path had no test | `tests/mem/gate_heap/` (leak-checked) |
| 11, 23, 24 | Empty and fully-rejected domains: what a collector and a carry commit | `tests/cond/domain_activation.spt` |
| 5 | Blank targets: **zero** coverage in the entire corpus before this step | `tests/discard.spt` |
| 11, 23 | A range built from a function's returned bounds, driving a collector domain and a shared statement gate | `tests/mem/gate_heap/` |
| 30, 31 | Out-of-bounds and failed-conditional print arguments | `tests/array/oob_print.spt` |

Confirmed by these fixtures and now normative in the plan (plan §7, plan §10):

- an ungated collector over an empty domain commits `[]` — the fixture seeds
  the destination first, so an inactive collector would print the seed instead
- a gated collector admitting no point keeps the previous target
- an empty-range carry keeps the old target — the RHS adds a constant, so a
  spurious zero-th iteration would be observable
- a gate that rejects every point advances no carry
- a ranged gate over a heap-returning call keeps the last admitted value and
  leaks nothing

"The seed is not a write" is not provable from program output; it belongs to
the Step 2 effect tests.

## 4. Shipped: `_` is a real per-slot discard sink

`_` used to be an ordinary typed binding that only the CFG exempted from
liveness and dead-write checks, while duplicate blank targets were permitted —
so every blank slot resolved to the *same* binding and blanks aliased each
other. Measured before the fix:

| Case | Before | After |
| --- | --- | --- |
| `_ = 1`, `_, b = FOuter(a, u)`, `c, _ = FOuter(a, u)` | works, no leak | unchanged |
| `_` at a second type in one script | compile error: `cannot reassign type to identifier. Old Type: I64. New Type: Str. Identifier "_"` | works |
| `_, _ = twoStr("a", "b")` | runs, **leaks 16 bytes** (`str_concat`) | no leak |
| the same statement twice | **aborts, SIGTRAP (exit 133), no output** | runs clean |

**`_` is now a per-slot sink: never bound, never typed.** The solver skips it
when binding LHS names, so it accumulates no type to collide with; `writeTo`
routes it to `drop` instead of `storeValue`; and the conditional
commit frees its temp rather than binding it. Ownership follows the borrow
rule — a discarded *temporary* is owned by the statement and released, while a
discarded value read from a *named* variable is borrowed and survives. A
discarded heap value produced inside a domain is released per iteration.
`tests/discard.spt` covers repeated blanks, mixed types, heap outcomes,
repeated statements, borrowed survival, and blanks under gates and ranges.

The alternative — deleting the special case so `_` is an ordinary identifier —
was rejected because it leaves no spelling for discarding an output. The trade
accepted: `_` stays a reserved special form across parser, solver, CFG, PIR,
and lowering.

In PIR terms the outcome behind a discard keeps its type, arity position, and
`YieldEffect` so cleanup can be derived, but the discard publishes no target
`WriteEffect` and no CFG event; it needs no third write-lattice state. Arity
still counts blank slots, so a multi-output RHS needs one blank per output.

## 5. Decided: print — one N-ary invocation, call-level atomicity

Print lowering runs with no active assignment bounds guard, so today:

- an out-of-bounds print argument **materializes its zero and still prints**
- a failed conditional argument **suppresses the whole line**
  (`compileCondOperands` ANDs every argument's conditions and gates the one
  `printAllExpressions` call)

**Decision: print is one N-ary intrinsic invocation, and the ordinary
call-merge rule applies** (plan §3). The invocation runs exactly once per
admitted point, only when every flattened argument slot yielded; an argument
failure that no closer `||` resolves suppresses the complete invocation and
its newline. A fallback resolves before the boundary:
`a, arr[oob] || -1, arr2[oob] || -2, b` emits `a -1 -2 b`, while
`a, arr[oob], arr2[oob], b` emits nothing. When every argument yields, slots
format in source order with one space between adjacent ordinary single-line
slots; a slot's formatter keeps its internal layout, so a whole-`Struct` slot
spans several lines inside the one invocation. An empty string is a
successful value, so `a, "", "", b` emits `a` and `b` separated by three
spaces, distinguishable from suppression. The atomic unit is the invocation —
one emission group — not necessarily one physical line.

The suppression outcome for a failed conditional matches today, and so does
most of its order: `compileCondOperands` evaluates the conditions first and
compiles sibling arguments only on the success branch, and `PrintPlan` runs
every argument's checks first too (plan §3). Step 6 changes one thing: an OOB
read becomes a check, so its materialized zero becomes invocation suppression
and its siblings no longer run. Row 30's outcome is retained while
its lowering reroutes off `compileCondOperands`; the baseline for both
failure kinds is pinned in `tests/array/oob_print.spt`.

Per-slot printing (a failed slot omitting only itself) was considered and
rejected in favor of the call rule: print is a call, and calls merge lanes.
Checks first already skips *evaluating* the siblings of a failed argument,
so the **gated print** (`c > 5 a, b`), which does not parse today
(`PrintStatement` has no gate field), adds no capability; it is planned after
the PIR cutover so that a statement's values take a gate with or without
targets (plan §9).

A direct `I64`/`F64` result carries no validity bit, and none is needed:
#123 removed the unwritten direct return instead of adding a
`{value, didWrite}` variant, since a call that runs writes every output
(plan §15).

## 6. Correction to the plan's deletion order

Step 1 was expected to confirm that migrating assignments and prints frees the
conditional and collector machinery. **It does not.** These helpers have
callers in *ordinary expression lowering*:

| Helper | Expression-side callers |
| --- | --- |
| `withCollectorPreparedLoopNest` ([collect.go:99](../compiler/collect.go:99)), and all of `collect.go` transitively | `compileInfixRanges` ([compiler.go:2118](../compiler/compiler.go:2118)), `compilePrefixRanges` (:2462), `compileDirectCallWithRanges` (:3124), `compileIndirectCallWithRanges` (:3142), `compileArrayRangeRanges` ([array.go:1126](../compiler/array.go:1126)) |
| `compileCondOperands` ([cond.go:883](../compiler/cond.go:883)) | `compiler.go:2129`, `:2468`, `array.go:1127` |
| `compileCondExprValue` ([cond.go:873](../compiler/cond.go:873)) | `compileArrayLiteralCell` ([array.go:441](../compiler/array.go:441)), `compiler.go:3126`, `:3149` |
| the `extractSlotConds` family and the condLHS frame | reached from the two helpers above; `compileInfixExpression` also reads the frame directly ([compiler.go:1845](../compiler/compiler.go:1845)) |
| `withCondRangeLoop` ([cond.go:940](../compiler/cond.go:940)) | `withCollectorDomain` ([array.go:377](../compiler/array.go:377)) |
| `withCondBranch` ([cond.go:1479](../compiler/cond.go:1479)) | `commitCallOutputAdapters` ([compiler.go:2360](../compiler/compiler.go:2360)) |
| all of `loop.go` and `bounds.go` | ranged expression lowering and `array.go` indexing throughout |

**Resolution (plan §16 rule 5):** expression-side orchestration migrates into
nested PIR regions during Steps 6-8, and plan Step 9 splits into 9a
(statement-only helpers) and 9b (orchestration helpers, deleted after the
expression paths migrate). Primitives — arithmetic and comparison emission,
storage, loop and guard emission — survive either way.

One refinement to that split: `evalConditions`, `andGates`, and `compileGate`
belong in **9a** despite `withCondRangeLoop` being shared. Its guarded arm runs
only when `condExprs` is non-empty, and the statement path
([cond.go:1051](../compiler/cond.go:1051)) is the only source of a non-empty
`condExprs` — `array.go:284` passes nil and `collect.go:62` merely forwards.
So the arm, its parameter, and that trio all die with the statement path, while
`withCondRangeLoop` survives as loop-nest emission.

## 7. Dead routing found while tracing

Cleanup candidates, independent of PIR:

- `branchCond`'s `onFalse` parameter receives an empty closure at both call
  sites.
- `compileCondOperands` and `compileCondExprValue` compute the same thing for
  `*ast.CallExpression` nodes; only the infix/prefix callers need the
  skip-the-node-itself variant.

## 8. Remaining thin rows

Deferred deliberately — each is cheap to add when its migration step starts:

- struct as a parameter, output, collector cell, or under a gate; no struct
  test exists in the leak suite despite `Str` fields (row 35)
- tables under a ranged gate or in the leak suite (row 36)
- a dependent range (`j = (i + 1):n`) combined with a collector and a gate in
  one callee
- a scalar-gated heap collector (row 18)
- a blank slot under a *ranged* gate (scalar gates, ranges, checked access, and ranged multi-output blanks are covered by `tests/discard.spt`)
