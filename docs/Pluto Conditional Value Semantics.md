# Pluto Conditional Value Semantics

How conditions behave depending on where they appear: as a statement gate, or as
a value inside an expression. This is the general model under
[Pluto Range Semantics](Pluto%20Range%20Semantics.md).

## Two positions, two meanings

A condition means different things in two places:

1. **Statement gate** — left of the value in `lhs = cond value`. Gates the whole
   assignment.
2. **Value position** — inside the value expression, e.g. `x * (y > 2 && 3)`.
   Produces a value.

The rule, in one line: **conditions left of the value gate the statement and keep
the old value on failure; conditions inside the value propagate their failure to
the nearest resolver — `=` keeps the old value, a collector cell zero-fills, and
`||` supplies the fallback; a failure reaching a call or print invocation
unresolved suppresses that whole invocation.**

Only the first form is a **statement gate**. It admits or rejects a shared
iteration point for every RHS expression and output in the statement. An `&&`
inside a value is a local value operator: it evaluates its right side lazily
when the left yields and propagates failure only through that containing value.
It does not gate the statement's iteration domain or its sibling RHS
expressions.

### Outcome and circuit model

A useful semantic model is that each value-producing operation has an abstract
outcome `(value, yielded)`, analogous to a circuit lane carrying `(data, valid)`.
This is not a Pluto tuple or a required runtime representation. The yield state
may be scalar, per output slot, per array element, or per range iteration,
depending on the value's domain.

The value and yield state are distinct: a successful condition may yield the
value `0`, while a failed condition yields no value. A statement gate consumes
the condition's yield state as a shared execution-enable signal. If it is off,
the iteration transaction does not exist and no RHS or output commit runs. A
value-position condition instead leaves the transaction in place and propagates
its local missing outcome to the nearest resolver. Assignment keeps old,
collectors preserve shape with zero-fill, and `||` supplies alternate data; a
failure reaching a print invocation unresolved suppresses the whole line (see
Status).

In short: **a statement gate controls whether an iteration transaction exists;
a value condition controls whether one data lane yields within an existing
transaction.** Filtering versus masking is the collection-level consequence of
that distinction.

## Statement gate: keep-old

A condition before the value gates the assignment. If it fails, no assignment
happens: an existing variable keeps its value, a new variable is zero.

```pluto
old = 99
old = b > 2  x * 3    # b <= 2 -> old stays 99
                      # b >  2 -> old = x * 3

new = b > 2  x * 3    # b <= 2 -> new = 0
```

A statement condition is one expression — comma means positional lists only,
everywhere. Conjunctions are spelled with the operator: a condition's
top-level `&&` chain is the statement's condition list, each conjunct
validated separately and short-circuited left to right, so
`x = a > 2 && b > 3  7` gates on both,
and bare range drivers conjoin into iteration domains — `grid = i && j [...]`
walks the cartesian product, `i < 8 && j > 2  v` a filtered one. A selection
by a bare range is a read as well as a driver, so it guards each iteration:
`arr[j]` admits only the points that exist, and `(n > 0 && arr)[j]` tests its
condition too (#184). A multi-cell
comparison (`Pair > Pair`, including string pairs) likewise gates on the
conjunction of its cells — every cell must hold.

```pluto
g = 99
g = Pair(1, 2) > Pair(0, 1)  7   # 1 > 0 and 2 > 1 -> gate on,  g = 7
g = Pair(1, 2) > Pair(1, 5)  8   # 1 > 1 fails     -> gate off, g stays 7
```

The multi-cell AND is not a conjunction operator smuggled into the gate: a gate
asks one question, *did the condition yield?*, and a multi-value expression
yields when it produces its complete value, i.e. every slot yields. Calls and
prints read their arguments the same way: a call runs, and a print prints, only
when every argument slot yields (see "Print invocation atomicity" under
Status). The same reading gives a `||` gate its OR semantics: `a > 2 || b > 3`
yields when either side does, and a multi-slot `||` resolves each slot before
the gate asks, so
`m = Pair(5, 7) > Pair(1, 8) || Pair(5, 7) > Pair(8, 1)  3` sets `m` though
neither side yields whole (slot 0 holds on the left, slot 1 on the right). It
is also why an **array cell is rejected** in a gate: mask comparison results do
not provide a scalar predicate, so a gate over one would look meaningful while
testing nothing. Operand and bounds failures still suppress mask production.

### Conditions are value positions

A condition is itself a value position: a comparison yields its LHS and chains,
and the gate asks "did that value-position expression yield?" (the conjunction of
its comparisons). So a chained comparison gates a range directly — the same
`i > 2 < 8` that filters in value position:

```pluto
arr = i > 2 < 8  [i * i]      # gate on 2 < i < 8        -> [9 16 25 36 49]
arr = [i > 2 < 8 && (i * i)]  # same gate, per cell      -> [0 0 0 9 16 25 36 49 0 0]
```

This holds in every condition slot: a statement gate, an `&&` condition, and a
scalar gate. The same rule applies everywhere, so there is no separate
"condition comparison" form to learn.

Because the chain binds to the **leftmost** operand (the value-position rule),
`i > 2 < 8` means `i > 2 AND i < 8`, but the math-natural `2 < i < 8` means just
`2 < i` — the `< 8` chains onto the constant `2` (`2 < 8`, always true), not onto
`i`. **Put the variable first** (`i > 2 < 8`), or use `&&` (`i > 2 && i < 8`),
for a two-sided bound. A `||` in a condition is an OR gate (`a > 2 || b > 2`)
that must be able to fail (a `|| value` fallback that always yields cannot
gate). Only whether it yields is read, so its sides need not share a type, as
in `n > 0 || f > 0.0` with `f` a float, and neither need those of an `||` an
`&&` only tests, as in `(nums[0] || names[0]) && 7`; their slot counts pair as
any operator's do. An `||` whose value is read, a comparison's operand
included, needs one type for its sides.

An index read is a condition too, wherever one is tested: as a gate or one of
its conjuncts, as an `&&` left side, and as the last side of an `||` that is
only tested. It yields where its index is in bounds, never by its value, so
`y = arr[i]  7` admits the statement where index `i` exists, an in-bounds zero
included, and keeps `y` where it does not; so do `y = i < n && arr[i]  7` and
`y = arr[i] && 7`. A read driven by a range is not a condition yet, even one
only a format width names (`Make("-n%(-k)d")[0]` with `k` a range); it waits
for the PIR migration's Step 7.

## Value position: propagate to the nearest resolver

A conditional inside the value does not resolve on the spot. It yields when its
condition holds; when it does not, the **failure propagates** outward through
the expression until something resolves it:

- `=` — the commit is skipped: an existing variable keeps its value, a fresh
  one keeps its zero seed.
- a collector cell — the cell zero-fills (shape is preserved).
- `||` — the fallback resolves it locally.

An unresolved failure that reaches an **invocation boundary** merges lanes
there: a failed call argument suppresses that call's complete output tuple,
and a failed print argument suppresses the complete print invocation and its
newline (see "Print invocation atomicity" under Status). A call that did run
writes every output (#123), so a failure inside a callee never reaches its
caller.

```pluto
y > 2          # yields y when y > 2, else fails    (the value is the left operand)
y > 2 && 3     # yields 3 when y > 2, else fails
```

`cond && value` is the value-position conditional AND: it yields its **right** side
when the left yields. Chains are last-wins (`a > 2 && b > 3 && 10` is `10` only
when both hold), and the right side is **lazy** — evaluated at most once, only
when the left yielded. Propagation composes through arithmetic:

```pluto
z = 99
z = x * (y > 2 && 3)   # y >  2 -> z = x * 3
                       # y <= 2 -> the failure rides through the *; z stays 99
```

Naming the temporary moves the resolver: `tmp = y > 2 && 3` resolves at `tmp`'s
own `=` (a fresh `tmp` keeps `0`), and `z = x * tmp` then always assigns. Inline
and named forms differ exactly by where the nearest resolver sits.

An `&&` chain is conditions followed by one value: every operand but the last
must be able to fail on its own, and the last is the value. The check covers
the whole chain, so grouping doesn't change it: `((n > 0) && 7) && 8` is
rejected like `(n > 0) && (7 && 8)`, since `7` is a value where a condition
belongs. An `||` chain follows the same rule, which checking each `||` on its
own already gives, since an `||` can fail only when its last fallback can.

Where nothing uses a chain's value, in a statement's condition or in an
operand of another `&&` before its last, the last operand only gates too, so
it must be able to fail as the others must (decided 2026-11-27): in
`(a > 2 && 5 || b > 5) && 7` the `&&` yields exactly where `a > 2` does, so
the `5` decides nothing, and the chain is rejected. So are
`((a > 0 && (a < 0 || 0)) || a < 0) && 7`, whose `|| 0` always yields, and
the gate `x = b > 9 || n > 0 && n 5`. A read may end such a chain, as it may
stand anywhere a condition does: it fails where its index is out of bounds, so
`(n > 0 && arr[9] || b > 0) && 7` asks whether index 9 exists. So may a range:
it runs the statement once per element, as a range driver does in a gate, so
`[(a > 2 && r || b > 9) && 7]` holds one `7` for each element of `r`.

## Fallback `||` resolves the failure

`||` supplies a chosen value when its left side fails to yield. Its left
operand must be able to fail; it is left-biased and chains:

```pluto
a > 2 || 7           # a when a > 2, else 7
a > 2 || b > 2 || 9  # a if a>2, else b if b>2, else 9
```

`&&` binds tighter than `||`, so `c && v || w` reads as `(c && v) || w` — a
per-slot if-else: `v` when `c` yields, else `w`.

```pluto
a > 2 && 3 || 7      # 3 when a > 2, else 7
```

The statement-gate spelling `x = a > 2  3 || 7` is instead an error — `a > 2`
gates the statement, leaving `3 || 7` as a value-position `||` whose left
operand cannot fail. And `cond && v || 0` reproduces an unconditional
zero-on-failure write where one is wanted.

`||` keys off the condition, not the resolved value, so a true condition whose
value happens to be zero is kept:

```pluto
a = 0
a < 2 || 7           # a < 2 is true -> yields a (0), not 7
```

The left operand need not be a bare conditional — it may **wrap** its condition
in arithmetic. Because value-position conditions propagate (the whole value gates
on them, the same conjunction that drives zero-fill), `||` attaches wherever a
value can fail and swaps its fallback in for the failure. `||` binds tighter
than arithmetic (see "Precedence" below), so a wrapped left side takes
parentheses:

```pluto
((i > 2 < 8) ^ 2) || -1.0   # i^2 when 2 < i < 8, else -1.0 (incl. i >= 8)
((a > 2) + 100) || -1       # a + 100 when a > 2, else -1
((a > 2) + (b > 3)) || -1   # a + b when both hold (conditions AND), else -1
```

Only a left operand with **no** condition and no index read anywhere in its
tree is rejected (`(5 + 3) || -1`, `a || -1`) — there is nothing that can
fail for `||` to catch. An index read fails where its index is out of bounds,
so `arr[i] || -1` is the element or `-1`, `(arr[i] + 1) || -1` is the element
plus one or `-1`, and `a[i] || b[j] || -1` tries each read in turn. A read
driven by a range does not count yet ("Checked-access fallback" under
Status).

## Precedence: conditions bind first

A comparison is a filter on the operand next to it, and it binds tighter than
arithmetic: `b > 3x` is `(b > 3)x`, which yields `b * x` when `b > 3`, and
`x ^ 4 > 3` is `x^(4 > 3)`. `&&` and `||` follow the same rule, so a condition
with its value and fallback is one term, and arithmetic combines terms:

```pluto
1 + b > 2 && 10 || 7            # 1 + ((b > 2 && 10) || 7): 11 when b > 2, else 8
b > 2 && 10 + a > 3 && 2 || 7   # (b > 2 && 10) + ((a > 3 && 2) || 7)
c && 2x                         # (c && 2)x, as b > 3x is (b > 3)x
(a > 2) + (b > 3) || -1         # (a > 2) + ((b > 3) || -1)
```

A calculation inside a comparison, a branch or a fallback's left side takes
parentheses:

```pluto
b > (3x)                    # compares b with the product
b > 2 && (10 + 2) || 7      # 12 when b > 2, else 7
c && (3x^2) || 0            # a whole term in the branch
((a > 2) + (b > 3)) || -1   # -1 when either comparison fails
```

When arithmetic leaves a fallback's left side unable to fail, as in
`b > 2 && 10 + 2 || 7`, which reads `(b > 2 && 10) + (2 || 7)`, the error names
the left operand the `||` took, `2`. Where the parentheses go depends on what
was meant: `b > 2 && (10 + 2) || 7` puts the calculation in the branch, and
`(b > 2 && 10 + 2) || 7` gives the whole sum the fallback.

Tightest to loosest:

| level | operators |
| --- | --- |
| calls and indexing | `F(x)`, `arr[i]` |
| prefixes | `-x`, `!x`, `√x` |
| comparisons | `<`, `>`, `<=`, `>=`, `==`, `!=` |
| ranges | `:` |
| conditional AND | `&&` |
| fallback | `\|\|` |
| powers, implicit multiplication | `^`, `3x` (`3x^2` is `3(x^2)`, and `2^3x` is `2^(3x)`) |
| multiplicative | `*`, `/`, `÷`, `%` |
| additive | `+`, `-`, `⊕` |
| shifts | `<<`, `>>`, `>>>` |
| bitwise and | `&` |
| bitwise xor | `⊻` |
| bitwise or | `\|` |

[Pluto Numeric Semantics](Pluto%20Numeric%20Semantics.md) states what these
operators do at their numeric limits.

Ranges sit between comparisons and `&&`, so `0:n > 2` is a range with a
conditional bound, and `c && 0:n` puts the whole range on the `&&`'s right
side. `⊕` groups left to right with `+` and `-`, so arithmetic after a join
applies to the joined array: `a ⊕ b + 1` is `(a ⊕ b) + 1`, and `a ⊕ (b + 1)`
adds to one piece.

## Parentheses are pure grouping

Parentheses only group — there is no parenthesized `(cond value)` expression
(`(a > 2 10)` is a parse error), and there are no comma conjunctions anywhere
(a statement condition is one expression). Write conjunctions with `&&`
(`c1 && c2 && v`), and use parentheses to choose what a gate or `||` attaches
to:

```pluto
x = a > 3  b < 5 || 10     # gate a > 3 (keep-old); || is the fallback for b < 5
x = a > 3 && b < 5 || 10   # one expression; either failure falls to || -> 10
```

In the first, `a > 3` gates the statement (keep-old) and `|| 10` catches only
`b < 5`. In the second, the `&&` chain yields `b` when both comparisons hold,
and the `||` resolves a failure of **either** link.

At an assignment root the two spellings agree: `y = a > 2 && 10` and the
statement gate `y = a > 2  10` both keep `y`'s old value when `a <= 2` — one
keep-old rule, reached by propagation or by the gate. The removed bracket form
`y = (a > 2 10)` was the odd one out (it always assigned, zero on failure);
spell that `y = a > 2 && 10 || 0`. A gate's condition is everything left of
its value, so when it is an `||`, the `&&` spelling needs parentheses:
`y = a > 2 || b > 5  10` agrees with `y = (a > 2 || b > 5) && 10`, while
`y = a > 2 || b > 5 && 10` reads as `a > 2 || (b > 5 && 10)` and gives `a`
when `a > 2`.

They also agree on ranges: a bare range in either value iterates (#146). They
differ in how often the condition runs. A statement gate's condition runs once
for each point of the statement's outer iteration domain, before the values,
whose RHS-local ranges run inside each admitted point; an `&&` condition is
part of its value, so it runs once for each element the value iterates. With
`Check` printing its argument and returning 1:

```pluto
i = 0:3
a = Check("gate") > 0 i       # prints gate once; a is 2
b = Check("and") > 0 && i     # prints and three times; b is 2
```

## Arrays

A collector cell is a value position, so the same rule applies: a failed cell is
zero, and `||` overrides.

```pluto
[i > 2]          # failed cells are 0   (zero-fill)
[i > 2 || -1]    # failed cells are -1
```

Each cell resolves locally and independently — a failed cell zero-fills (or takes
its `||` fallback) without gating the rest of the literal or the enclosing
assignment. This holds whether the cells are scalar or range-driven: `[a > 99]`
is `[0]` (not `[]`), and `[a > 2  a > 99]` is `[5 0]` (not empty or kept-old).
An `&&` cell propagates into the same resolution: `[b > 2 && 5]` zero-fills when
the condition fails, and `[b > 2 && 5 || -1]` takes the fallback instead.

An array-valued cell resolves the same way: a failed one is a row of zeros and
runs nothing past its checks, so a call on a failed read doesn't run. With
`a = [1 2]`, `d = [1 2]` and `i = 0:3`, `[a ÷ d[i]]` is `[[1 2] [0 1] [0 0]]`,
while `i < 2 [a ÷ d[i]]` gates the third row out. The row takes the shape its
operands show (an array it divides, a row it reads, a literal), or else the
shape of the rows that yield. A cell whose shape isn't shown that way, such as
a call, a `⊕` or a ranged literal, stays empty when no row yields; PIR plans to
require a fallback there (below).

Planned nested range construction after PIR migration follows the same rule. A
failed child contributes a zero-filled array of its expected shape; an explicit
array fallback overrides it:

```pluto
[i > 0 && [F(i, j)]]                  # failed i positions get a zero row
[i > 0 && [F(i, j)] || [j && -1]]    # failed i positions get a -1 row
```

The expected child shape must be known or derivable from bound range domains.
When it is not, the source must supply a shape-bearing fallback such as
`|| [j && 0]` for a zero row or `|| [j && -1]` for a different fill value.
With that in place, Pluto never invents an empty, padded, or flattened child.
This is value-position resolution and preserves the outer domain; a statement
gate instead rejects the complete iteration point.

Spacing separates cells, and operators glue their operands into one cell:

```pluto
[a > 3  b < 5 || 10]     # two cells
[a > 3 && b < 5 || 10]   # one cell
```

A named prefix-only operator such as `√` can start a cell even when it touches
the previous cell. A run such as `-√` has no operator of its own. It can start
the next cell when a space separates it from the previous value.

```pluto
[a - √b]    # one cell: a minus √b
[a -√b]     # two cells: a and -√b
[a-√b]      # error: operator -√ is not defined
[a√b]       # two cells: a and √b
```

A direct array comparison follows the same rule element-wise: `arr > k` is a
**mask** — each cell keeps its left value where the comparison holds, else 0, *in
place* (length- and position-preserving). It is the scalar "yield the left
operand, else 0" applied per element, so it stays consistent with the collector
cell above and with array arithmetic (`+`, `*`): `arr1 > arr2` zips each
dimension to its minimum, while `arr > scalar` spans the array and broadcasts
the scalar.

```pluto
[1 3 5 7] > [0 4 4 8]    # [1 0 5 0]   (failed cells masked to 0, in place)
[4 8 1] > 3              # [4 8 0]      (array length, scalar broadcasts)
[1 3 5 7] > [0 4]        # [1 0]        (zip to min length; surplus dropped)
```

A failed comparison means "this element did not pass" (0 in place); a missing
element from a length mismatch is dropped, never zero-filled — so no fabricated 0
ever reaches a value. Strings stay lexicographic. (A range-driven comparison over
a *stream* still skips rather than masks — see
[Pluto Range Semantics](Pluto%20Range%20Semantics.md).)

## Multi-return comparisons

A comparison over multi-valued operands (`Pair(...) > Pair(...)`,
`Mix(...) > Mix(...)`) resolves **per slot** in value position — each slot behaves
exactly as the single-value comparison would, independent of its siblings, with no
all-or-nothing. An array slot is an element-wise mask (it overwrites its target). A
scalar slot yields its left operand where the comparison holds, and otherwise keeps
the target's prior value — `0` for a fresh target, the existing value for an
existing one — the same keep-old-on-false a bare comparison gives.

```pluto
a, b  = Pair(1, 5) > Pair(2, 4)   # 0 5      (fresh: 1 > 2 keeps 0; 5 > 4 -> 5)
r, n  = Mix(2) > Mix(1)           # [2 3] 2  (array slot masks; scalar slot yields)
n2 = 99
r2, n2 = Mix(1) > Mix(2)          # [0 0] 99 (array overwrites; scalar 1 > 2 keeps 99)
```

Per-slot resolution follows the value through its expression. A slot's conditions
merge along dataflow: chaining a multi-return comparison chains each slot
(`Pair > Pair < Pair` — the leftmost operand binds per slot, its conditions AND
slot-wise), and arithmetic over one stays per slot (`(Pair(5, 7) > Pair(1, 8)) +
Pair(0, 0)` → `5 0` fresh — the failing slot keeps old and its combine never
runs). A `||` falls back **per slot**: slot *i* takes the right side only when
slot *i* of the left failed to yield, a fallback beats keep-old, and a slot where
both sides fail keeps its old value (`Pair(5, 7) > Pair(1, 8) || Pair(0, 0)` →
`5 0`). A `||` inside an operand resolves to its value before the compare
(`Pair(a > 2 || 7, b) > Pair(1, 1)`). An array-mask comparison adds no failure
of its own, but still inherits operand and bounds failures; `||` only supplies
comparison fallback behavior for scalar slots.

Slots merge where an expression produces its outputs together: a **call's**
outputs all share every argument's condition (ANDed), so `Sum2(Pair(5, 7) >
Pair(1, 8))` is gated whole — a failing argument comparison skips the call and
keeps old, the same hoisting rule a scalar call argument gets
(`q = Sum2(k > 9, 3)` keeps `q` when `k <= 9`). A call is also how a fallback
covers a condition's slots as a whole:
`Pair(Pair(5, 7) > Pair(1, 8)) || Pair(-1, -1)` gives `-1 -1`, where the bare
`||` gives `5 -1`.

The cell-wise **AND** (every cell must hold) applies only where a multi-cell
comparison is a **gate/condition** (`Pair(1, 2) > Pair(0, 1)  value`, including
chained gates `Pair > Pair < Pair  value`) — never to the value itself. A ranged
statement condition gates iterations without changing the value's per-slot
semantics.

A value-position `&&` zips slots like `||` does: slot *i* of the right side
commits exactly when slot *i* of the left yields, so a multi-cell condition
gates a multi-value right per slot, not as a unit
(`Pair(1, 2) > Pair(0, 5) && Pair(7, 7)` → `7 0`).

Value operators pair their sides' slots the same way, `&&`, `||`, arithmetic and
comparisons alike: by position, a side with a single slot repeating to match
the other. Counts that differ and are both above one are rejected. One
condition gating a multi-value right repeats over it
(`x, y = a > 2 && Pair(10, 20)` gates both slots together, like the statement
gate), and a single value gated by a multi-slot condition repeats under each
slot's own condition (`x, y = Pair(5, 7) > Pair(9, 2) && 9` keeps `x` and sets
`y` to 9). A value operator never folds a multi-slot condition:
`p = Pair(5, 7) > Pair(1, 2) && 9` has two values for one target and is
rejected, and checking that every slot holds takes a statement gate, which
admits only when every slot yields (`p = Pair(5, 7) > Pair(1, 2)  9`), or an
explicit `&&` chain (`5 > 1 && 7 > 2 && 9`). A gate's top-level `&&` chain is
not this operator but the statement's condition list: each condition gates on
its own, so their counts need not line up. With `Three` returning three
values, `x = Pair(1, 2) > 0 && Three(1) > 0  7` checks all five slots, though
the same `&&` in value position is rejected; an `&&` under a gate's `||` is the
operator again, and pairs its sides.
A single fallback repeats to every slot that needs it
(`Pair(2, 4) > Pair(3, 3) || -1` → `-1 4`), and a single operand to every slot
of arithmetic or a comparison (`Pair(1, 2) * 2` → `2 4`; `3 > Pair(1, 5)` →
`3 0` fresh). A call in a repeated value runs once, and each slot that takes a
string or array owns its own copy. A slot is one of a call's returned values, so
an array returned as one value repeats whole.

Every operand is evaluated at most once, in the order "Evaluation order: checks
first" below describes. The `&&` and `||` right sides are lazy: each is
evaluated only when a slot its context still needs depends on it — a needed
slot whose left side yielded, for an `&&`, or that its left side left empty,
for an `||`. A statement needs every slot of its value
and a gate every slot of its condition; an `&&` or `||` passes its need to its
left side, arithmetic, negation and comparisons pass each slot's need to their
operands, less the slots a check before that operand has failed, and a call or
an index needs every slot of its operands whenever it runs. So `c > 0 && (a > 2 || 7)` composes (the inner `||` resolves inside the
gated arm), and regrouping a chain keeps the calls it makes: with `p` standing
for `Pair(1, 2) > Pair(0, 5)`, which fails its second slot, and `q` for
`Pair(1, 2) > Pair(5, 0)`, which fails its first, neither `p && (q && F())` nor
`(p && q) && F()` calls `F`. Nor does `p && ((p || F()) > 0)`, whose `&&`
needs only the comparison's first slot, which the `||` fills from `p`, or
`(p && Pair(10, 20)) > (p || F())`, whose right operand is needed only where
the left one yielded. A fallback runs only if at least one needed slot is still
empty, so in `p && ((Pair(10, 10) ÷ (p || Pair(F(), F()))) > 0)` no `F` runs
and nothing divides by the slot the `||` leaves empty. A call still runs whole
whenever a slot it feeds is needed: `p && Pair(7, 7 ÷ n)` divides by `n`
though only its first slot is needed.

An **out-of-bounds read is a failed condition on the lanes it feeds**, and it
propagates like any other failure. Comparisons and calls are not resolvers:
they pass the failure onward without judging a fabricated zero — a comparison
fed by an OOB read fails its lanes, and a call with an OOB argument fails its
whole output tuple as a unit. The **nearest enclosing resolver** then decides:
`x = arr[oob]` and `x = arr[oob] > 0` keep `x` (the resolver is `=`); sibling
expressions in one statement commit independently (`a, b = arr[oob], 5` keeps
`a`, sets `b`); `x = arr[oob] > 0 || -1` and `x = arr[oob] || -1` take `-1`; and
`Id(arr[oob]) || -1` reaches the fallback after the call propagates its tuple
failure (see "Checked-access fallback" under Status).
An unevaluated `||` right side cannot fail anything. Inside a collector
or fixed-array cell, an **unresolved** OOB zero-fills that cell to preserve
shape — unresolved meaning no closer resolver claimed it first: in
`[arr[oob] || -1]` the `||` wins and the cell holds `-1`.

## Evaluation order: checks first

A **failure scope** is the region one resolver closes — an RHS slot, a print
invocation, a collector cell, an `||`'s left side — and its **checks** are the
comparisons and checked accesses whose failure reaches that resolver. Each
scope runs its checks first, each with the operands it needs evaluated by the
same rule, and a slot stops at its first failed check. Checks that do no work
run before those that do, each group in source order. The scope's other work
then runs in source order, only for the slots that passed, reusing what the
checks computed; a call that feeds several slots runs when any of them passed.
A failed slot runs nothing beyond its checks (`Loud` prints its argument and
returns it):

```pluto
r1, r2 = Pair(Loud(a), c > 5)  # c <= 5: Loud doesn't run, r1 and r2 keep old
x = Loud(1) + arr[i]           # i out of bounds: Loud doesn't run, x keeps old
x = (Loud(1) > 0) + (c > 5)    # c <= 5: Loud doesn't run, x keeps old
x = arr[7 ÷ n] + (n != 0)      # n = 0: nothing divides, x keeps old
res = 1
res = Fact(n - 1) * (n > 1)    # n <= 1: res stays 1 and Fact isn't called
```

A check does work if it holds a call, a `⊕`, an array literal, or a `÷` or `%`
by anything but a nonzero number literal such as `2` or `-0.5`: the operations
that can print or stop the program. Any other array arithmetic, and a string
with a marker in it, can do neither, so they count as no work though they
allocate. The rule goes by how a divide is written, so `f ÷ g` counts as work
even where both are F64 and it can't stop. Two checks that do work keep their
order, so with `n = 0` `x = ((7 ÷ n) > 0) + (Loud(n) > 0)` stops.

A comparison that does no work therefore guards every call beside it, wherever
it is written, as a statement gate or an `&&` left side does. One that does
work guards the checks after it that do, and all of the scope's other work. A
failure that a collector cell or an `||` resolves is not a check of the scope
around it: `Pair(Loud(1), [3 > 5])` calls `Loud` and yields `1 [0]`. Effects
follow the same order: a check's own calls run before the work it gates, so
`x = io() + (io() > 0)` runs the second `io()` first, and a statement boundary
keeps text order (`v = io()`, then `x = v + (v > 0)`).

An `||` that can fail is one check. One that cannot is work, so
`((1 > 9) || Loud(2)) + (1 > 2)` calls no `Loud`, and
`Loud(1) + ((1 > 9) || Loud(2))` calls `Loud(1)` first. An `&&` under an
operator splits: the checks in its sides are checks of the scope around it, and
the rest of it is work, so `((1 > 0) && Loud(5)) + arr[oob]` calls no `Loud`,
and `((1 > 0) && Loud(1)) + ((arr[0] + Loud(2)) && Loud(3))` calls its `Loud`s
in source order. Its sides still run in order, so a check in a later side waits
for one in an earlier side that does work: `((Loud(1) > 0) && (c > 5)) + 1`
calls `Loud` whatever `c` is.

**Status (decided; PIR Steps 6–8):** the statements PIR plans follow this
order, most assignments with no range among them. The rest keep the older
lowering: prints, ranged statements, and assignments of a string or an array
that an operator makes from a condition, where a call argument or a cell holds a
condition or an index read, or where a comparison gives an array mask, with a
few rarer shapes. It runs a scope's comparisons in source order, whatever work
they do, each `||` where it stands among them, and tests an out-of-bounds read
where it is read. After a failed comparison, the calls and divides in that
slot's later checks and other work don't run there either. So with `t` and `u`
strings and `Str` returning one, `((t > "z") || Str(2)) ⊕ (u > "z")` still
calls `Str`, and `(ws[oob] ⊕ "!") ⊕ (Str(7 ÷ n) > "a")` still stops where `n`
is 0. A comparison with no range runs before the loop of a ranged check beside
it. PIR Step 6 is planned to make prints and the remaining assignments with no
range check first, and ranged statements and collector cells follow when they
migrate in Steps 7 and 8.

## Why this model

- **One propagation rule:** every failed condition — a comparison, an `&&`, an
  out-of-bounds read — travels the same dataflow lanes, and the resolvers are
  few and explicit: `=` keeps old, a collector cell zero-fills, `||` supplies
  the fallback, and an unresolved failure at a call or print invocation
  suppresses the invocation. There is no second, locally-resolving conditional
  form.
- **The two spellings agree:** the statement gate and value-position
  propagation share the keep-old rule at `=`, so `y = a > 2  10` and
  `y = a > 2 && 10` mean the same thing at a root.
- **No fabricated zeros:** a failed slot skips its commit instead of
  materializing a sentinel `0` that flows onward; zeros appear only where a
  resolver deliberately introduces them (a fresh seed, a cell's zero-fill, an
  explicit `|| 0`). `x ÷ 0` makes no zero either: it stops the program; see
  [Pluto Numeric Semantics](Pluto%20Numeric%20Semantics.md).
- **Checks guard work:** a slot that fails runs nothing beyond its checks, and
  the checks that do no work run first, so a comparison among them guards the
  calls beside it wherever it is written — a base case stops a recursion — the
  same way a statement gate or an `&&` does.

## Status

- **Implemented:** statement gates (keep-old); conditional printing — print
  position is value position, the target-less case of propagation: a comparison
  prints its yielded LHS, a failure prints nothing, a ranged comparison filters
  to admitted elements, and the explicit boolean spelling is `cond && 1 || 0`.
  That resolution suppresses the **entire invocation and stays so** —
  retained language behavior under "Print invocation atomicity" below, which
  keeps evaluating conditions before siblings, stops checks at the first
  failure, and changes the out-of-bounds case (today a materialized zero
  prints). ("Gated print" names the planned no-comma syntax, not this.)
  `||` fallback in value and
  condition position (per slot over multi-return values); value-position
  comparisons (yield the left operand), resolved per slot through chains,
  arithmetic, and `||`/`&&` by one extraction pass; the value-position
  conditional `&&` (yields its right side per slot, lazy right, last-wins chains, binds
  tighter than `||`, so `c && v || w` is a per-slot if-else); comparisons, `&&`
  and `||` bind tighter than arithmetic (#151, "Precedence"); conditions are
  value positions, so chained comparisons gate directly (`i > 2 < 8`,
  leftmost-binding, including chained multi-return gates) in every condition
  slot, and an index read without a range is a condition there too, testing
  its in-bounds bit; collector zero-fill; array masks (element-wise,
  length-preserving).
- **Conjunction conditions:** short-circuit `&&`/`||` over conditions; a
  multi-cell comparison in a condition slot gates on the cell-wise AND —
  every cell must hold. Heap operands (e.g. string cells via `⊕`) are freed
  after gating.
- **Removed:** the parenthesized `(cond value)` expression and comma
  conjunctions everywhere — a statement condition is one expression, comma
  means positional lists only. Parentheses are pure grouping; write
  `c1 && c2 && v` for the conjunction, and `cond && v || 0` where the old local
  zero-on-failure resolution is wanted. Propagation now applies everywhere —
  `(a > 2 && 10) + 1` keeps the old value when `a <= 2`, exactly like
  `(a > 2) + 1`.
- **Print invocation atomicity (decided; OOB case not yet implemented):**
  print is **one N-ary invocation**, and the ordinary call rule applies to it:
  an argument failure that no closer `||` resolves suppresses the complete
  invocation and its newline, exactly as `Id(arr[oob])` keeps `Id`'s whole
  output tuple old. A fallback resolves before that boundary, so
  `arr[oob] || -1, val1` emits `-1 val1` and
  `a, arr[oob] || -1, arr2[oob] || -2, b` emits `a -1 -2 b`, while
  `arr[oob], val1, val2` and `a, arr[oob], arr2[oob], b` emit nothing at all.
  When every argument yields, all slots format in source order with one
  separator between adjacent slots; an empty string and an in-bounds zero are
  successful values, so `a, "", "", b` emits `a` and `b` separated by three
  spaces — distinguishable from a suppressed invocation. The invocation is
  the atomic unit, not one physical line: a slot's formatted representation
  may itself span lines, as whole-`Struct` printing does, and suppression
  removes all of it. Failed-conditional suppression is today's behavior,
  retained with its order — the arguments' checks run first and stop at the
  first failure, so `"print", 1 > 2, Loud(8) > 0` calls no `Loud` and a
  suppressed invocation evaluates none of its other arguments ("Evaluation
  order: checks first" above). This is the general
  invocation rule, not a print special case: neither
  `F(sideEffect(), failingArg)` nor `F(failingArg, sideEffect())` runs the
  side effect. The out-of-bounds case changes: today an OOB argument
  materializes a zero, its sibling arguments run, and the line prints; under
  the decided rule the read is a check, so the invocation is suppressed
  before anything else runs. A suppressed invocation still releases what its
  checks allocated. A direct-return argument carries no validity bit, and
  #123 removed the need for one instead of adding it: a body that runs writes
  every output, so a print argument that is a call either yields or failed
  before the call ran.
- **Checked-access fallback (implemented for a read left of `||`):** the
  nearest resolver wins, so `x = arr[oob] || -1` assigns `-1`, and in print
  position `arr[oob] || -1, val1` emits `-1 val1`. The fallback tests the
  yielded/in-bounds bit, never the value: an in-bounds zero yields `0`. The
  read may sit anywhere in the left side a condition may: alone, wrapped in
  an operator or passed through a call (`(arr[i] + 1) || -1`,
  `Id(arr[i]) || -1`), or as the last alternative of the `||` before it, so
  `a[i] || b[j] || -1` tries each in turn; where the last side is a read
  that fails too, nothing yields and the target keeps its value. The rule is
  not the fallback's own: a read is a condition wherever one is tested, a
  statement gate and an `&&` left side included ("Conditions are value
  positions"). Not yet legal, and rejected with "logical OR in value position
  requires a conditional left operand": a left side whose only read is
  driven by a range (`arr[i] || -1` or `(arr[i] + 1) || -1` with `i` a
  range, or `Make("-n%(-k)d")[0] || -1`, whose format width names `k`),
  planned with the PIR migration's Step 7. Beside a read without a
  range or a condition, a ranged read already falls back per iteration.
  `tests/array/oob_fallback` pins the behavior, and `tests/cond/logical_ops`
  the read as a gate and as an `&&` left side.
- **Gated print (planned after PIR; not current syntax):** a no-comma
  prefix form, `c > 5 a, b`, rejects the whole line without evaluating its
  values, as an assignment's gate does for its statement. It prints what
  `c > 5 && a, b` prints today, so it adds no capability. It gives a
  statement's values the same gate with or without targets, and it says on
  the line that the condition covers all of it: in an assignment `&&` guards
  one slot, and only the print invocation boundary makes it guard a line. A
  failed argument still suppresses the whole line, gated or not ("Print
  invocation atomicity"). It does not parse today — `PrintStatement` has no
  gate — and needs its own parser, AST, and solver work, in its own PR. A
  read as its gate tests the access's in-bounds bit rather than its value, as
  an assignment's gate does, so an in-bounds zero still admits the region.
- **Ranges:** an `&&` may be range-driven. In a collector it iterates and
  zero-fills failed cells (`[i > 2 && i]` → `[0 0 0 3 4]`,
  `[i > 2 && (i * 10)]` → `[0 0 0 30 40]`); at an assignment root failing
  iterations keep the destination, so the last yielded value wins
  (`r = i > 2 && i` → `4`, and `r = i < 2 && i` → `1` — the failing tail keeps
  the yield from `i = 1`).
