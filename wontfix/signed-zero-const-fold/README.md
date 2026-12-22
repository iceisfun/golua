# signed-zero-const-fold

## What

Subtracting a **parenthesized** integer literal `(0)` from negative zero keeps
the IEEE 754 sign in golua and loses it in reference Lua:

```lua
string.format("%.17g", ((-0.0)) - (0))   -- golua: -0   reference: 0
```

Neither implementation folds this expression: both leave a floating-point zero
result to run time. The difference is in the instruction. Reference Lua compiles
`x - n` with a small integer literal `n` as `x + (-n)` (`OP_ADDI`), and
`-0.0 + 0` is `+0.0`. golua does the same for a bare literal, so `-0.0 - 0` and
`x - 0` print `0` on both, but it does not look through the parentheses and emits
a real subtraction for `(0)`. With a float zero (`x - 0.0`) or a zero held in a
variable, both subtract and give `-0.0`.

## Why this won't change

golua is the *more* correct of the two here. Under IEEE 754:

- `(-0.0) - (+0.0)` is `-0.0` (subtracting +0 never flips a sign).

The reference's `+0.0` is an artifact of its instruction selection, not a
guarantee Lua programs can rely on (`x - 0` and `x - 0.0` already differ there).
Matching it here would only extend the loss of a correct sign bit to one more
spelling.

`-0.0` and `+0.0` are equal under `==`, hash to the same table key, and differ
only in `1/x` (→ `-inf` vs `+inf`) and in `%.17g`/`%a` formatting — so this has
no effect on ordinary arithmetic.

## Where this lives in the source

- [`compiler/compile_expr.go`](../../compiler/compile_expr.go) — `smallIntConst`
  (recognizes only a bare literal) and `foldArith` (declines a zero result).
- Regression test pinning that zero results are not folded:
  `TestConstantFoldNegativeZero` in
  [`compiler/compiler_test.go`](../../compiler/compiler_test.go).

## Related

Differential finder: `coercionfuzz` in `golua-conformance` (allowlisted there as
a platform won't-fix so its corpus reaches empty).
