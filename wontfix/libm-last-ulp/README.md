# libm-last-ulp

## What

Transcendental and irrational floating-point functions can differ from the
reference interpreter in the **last units in the last place (ULP)** of the
result, for some inputs:

```lua
string.format("%.17g", 2.5 ^ 131)
-- golua:    1.3494013367335074e+52
-- lua5.5.0: 1.3494013367335069e+52
```

Affected operations include `^` (pow), `math.sin/cos/tan`, `math.asin/acos/atan`,
`math.exp` and `math.log`. `math.sqrt` is correctly rounded on both and always
agrees, as do exact powers such as `2^53`.

Many differences are 1 ULP, but not all: `^` with large exponents can differ by
tens of ULP, and `math.acos` loses precision for arguments close to 1
(`math.acos(1 - 1e-12)` agrees with reference Lua to only about 11 digits).

### Large-argument trig is *more* than last-ULP

For trig functions of **large** arguments the difference grows well past one ULP
— hundreds to thousands of ULP — because the result depends on *argument
reduction* (computing `x mod 2π` for a huge `x`), which Go's `math` and the
platform libm implement differently:

```lua
string.format("%a", math.tan(0x1.0b7f1eae38000p+39))  -- ~86 ULP apart
string.format("%a", math.cos(0x1.6013f070d1452p+927)) -- ~1270 ULP apart
```

This is the *same* Go-vs-libm root cause, not a distinct bug. For the largest
arguments the result has little meaning anyway: once `|x|` exceeds `2^55`,
consecutive doubles are spaced more than `2π` apart, so a rounded input no longer
identifies which period it lands in. Reduction error is amplified near the poles
of `tan` and the zeros of `sin` and `cos`. The
`mathfuzz` finder therefore feeds random doubles only to the *exact* functions
(`sqrt`/`floor`/`ceil`/`abs`/`modf`/…), never to transcendentals, so it does not
manufacture this expected noise.

## Why this won't change

golua computes these with Go's [`math`](https://pkg.go.dev/math) package;
reference Lua calls into the platform C library (libm, typically glibc). They are
*different implementations* of functions that IEEE 754 does not require to be
correctly rounded, and they disagree on the final bits for some inputs. glibc is
often the more accurate of the two.

Matching the reference bit-for-bit would require golua to ship and call its own
copy of a specific libm version, which contradicts being a pure-Go
implementation and would still only match *one* platform's libm. We accept the
difference.

## Where this lives in the source

- [`stdlib/math.go`](../../stdlib/math.go) — every `math.*` function delegates to
  Go's `math` package.
- The `^` operator: the VM arithmetic path, [`vm/vm_arith.go`](../../vm/vm_arith.go).

## Related

Differential finders `formatfuzz`, `coercionfuzz`, and the math sweeps in
`golua-conformance` treat last-ULP transcendental differences as a platform
won't-fix and corroborate that a flagged math difference is *only* last-ULP
before reporting it.
