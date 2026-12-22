# GoLua Performance Benchmarks

## Running Benchmarks

```bash
go test -bench=. -benchmem -count=6 ./bench/ | tee bench.txt
```

The `-count=6` flag runs each benchmark 6 times for statistical significance.

## Comparing Results

Use [benchstat](https://pkg.go.dev/golang.org/x/perf/cmd/benchstat) to compare runs:

```bash
# Save baseline
git stash  # or checkout baseline commit
go test -bench=. -benchmem -count=6 ./bench/ > old.txt

# Switch to new code
git stash pop  # or checkout new commit
go test -bench=. -benchmem -count=6 ./bench/ > new.txt

# Compare
benchstat old.txt new.txt
```

Install benchstat:

```bash
go install golang.org/x/perf/cmd/benchstat@latest
```

## Benchmark Suite

| Benchmark | Script | Subsystems |
|---|---|---|
| Primes | primes.lua | numeric for, integer arithmetic, branch, table |
| Sort | sort.lua | table indexing, function calls, comparator |
| BinaryTrees | binarytrees.lua | recursion, allocation, GC |
| NBody | nbody.lua | floating-point math, table reads, register pressure |
| TableChurn | table_churn.lua | table alloc/insert, GC |
| CoroutinePingPong | coroutine_pingpong.lua | coroutine create/resume/yield |
| StringConcat | string_concat.lua | string alloc, concat operator, GC |
| ClosureAlloc | closure_alloc.lua | closure creation, upvalue capture |
| Metamethod | metamethod.lua | __add dispatch, dynamic call overhead |
| StringFormat | string_format.lua | string.format with integer, string, float and hex conversions |
| StringBuild | string_build.lua | number/string concat, tostring, tonumber, table.concat |
| StringPattern | string_pattern.lua | find, match, gmatch, gsub |
| TableLib | table_lib.lua | table.insert/remove/unpack, sort with a comparator |
| MathLib | math_lib.lua | math library calls (native call overhead) |
| Fib | fib.lua | recursive Lua calls |
| OOP | oop.lua | method calls through `__index` inheritance |
| Closures | closures.lua | calls that read and write upvalues |
| NativeCalls | native_calls.lua | short library calls, generic for over ipairs |
| Arith | arith.lua | integer and float arithmetic, comparisons, while loops |
| Queens | queens.lua | recursion, table reads, branches |
| Conditions | conditions.lua | and/or conditions |

The `Embed*` benchmarks (`bench_embed_test.go`) measure what a Go host pays
around the Lua code: creating a VM, compiling, calling a Lua function, passing
tables in and out, coroutines, and calls under a deadline.

## Metrics

Each benchmark reports three metrics via `go test -benchmem`:

- **ns/op** - wall-clock time per iteration
- **B/op** - bytes allocated per iteration
- **allocs/op** - heap allocations per iteration

## Methodology

- Each script benchmark compiles the Lua script once, then runs it N times, each time on a fresh VM.
- The stdlib is loaded for every iteration to reflect realistic usage.
- `b.ResetTimer()` excludes compilation from timing.
- Scripts use fixed seeds or deterministic inputs for reproducibility.

## Reading sec/op: NBody depends on code placement

Some benchmarks in this suite report a sec/op that depends on *where* code lands
in the binary, not only on what the code does. In a pad sweep (see below) of ten
builds that differ only in the size of a function that never runs, NBody's best
time ranged from 32.3 to 34.5 ms/op, 7% apart, while repeated runs of one build
mostly agreed within 1%. BinaryTrees stayed within 2% (i7-14700KF, one
performance core, Go 1.27). A change that touches an early file in `vm/` can
move the interpreter's hot functions without altering a single executed
instruction.

Pinning (`taskset` + a fixed `GOMAXPROCS`) removes thermal noise but does *not*
remove this. `benchstat` will happily report `p=0.000` on the artifact.

Before crediting a change with a sec/op win of this size:

1. Check whether the machine code even changed:
   `go tool nm -size ./bench.test | grep -E 'vm\.\(\*VM\)\.(execute|call|doCall|arith)$'`
   Identical sizes across the two builds means identical code, so any delta is
   placement.
2. Run a **pad sweep** control. Insert an inert, never-executed function into an
   early file of the `vm` package (`vm/function.go` works) and rebuild at several
   pad sizes. Check with `go tool nm` that the addresses of the functions above
   moved. If the *unmodified* baseline reaches the "optimized" time, the win
   is placement.

The pad must survive dead-code elimination, or the binary is unchanged and the
control silently passes. An unexported, unreferenced function is deleted by the
linker. Guard the call with a package-level `var` that is never set:

```go
var padEnabled bool // never set; keeps padNeverCalled reachable
var padSink int

//go:noinline
func padNeverCalled(n int) int {
    s := 0
    for i := 0; i < n; i++ {
        s ^= s >> 2
        s = s*31 + i
    }
    return s
}

// at the top of NewClosure:
if padEnabled {
    padSink = padNeverCalled(len(proto.Upvalues))
}
```

Confirm it is actually in the binary: `go tool nm bench.test | grep padNeverCalled`
must print one symbol, not zero.

What to trust instead:

- `allocs/op` and `B/op` reproduce almost exactly from run to run. Prefer them.
- A sec/op delta is credible when it tracks a real allocation change *and*
  reproduces on both the `master` (5.5) and `lua_5_4_8` branches, whose diverged
  VM cores give different code layouts.

## Tips

- Close other workloads when benchmarking for stable results.
- Use `-benchtime=3s` for longer runs if results are noisy.
- Use `-run=^$` to skip unit tests: `go test -run=^$ -bench=. -benchmem ./bench/`
- Pin to a single CPU for less variance: `GOMAXPROCS=1 taskset -c 2 go test -run=^$ -bench=. ./bench/`. On a hybrid CPU pick a performance core and always the same kind.
