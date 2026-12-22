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
| Arith | arith.lua | integer and float arithmetic with constants, comparisons, while loops |
| Conditions | conditions.lua | conditions built from and/or |
| Queens | queens.lua | recursion, integer comparisons, table reads and writes |
| Fib | fib.lua | recursive Lua calls |
| OOP | oop.lua | method calls through `__index` inheritance |
| Closures | closures.lua | calls that read and write captured variables |
| NativeCalls | native_calls.lua | short library calls, generic for over ipairs/pairs |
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

The `Embed*` benchmarks (`bench/bench_embed_test.go`) measure what a Go service
pays per VM and per request around the Lua code: creating VMs, compiling, running
a module, calls into Lua with and without a deadline, table marshaling, and
coroutines.

## Metrics

Each benchmark reports three metrics via `go test -benchmem`:

- **ns/op** - wall-clock time per iteration
- **B/op** - bytes allocated per iteration
- **allocs/op** - heap allocations per iteration

## Methodology

- Each script benchmark compiles the Lua script once, then runs it N times on a fresh VM.
- The stdlib is loaded for every iteration to reflect realistic usage.
- `b.ResetTimer()` excludes compilation from timing.
- Scripts use fixed seeds or deterministic inputs for reproducibility.

## Reading sec/op: NBody and BinaryTrees can depend on code placement

Some benchmarks in this suite can report a sec/op that depends on *where* code
lands in the binary, not only on what the code does. With earlier versions of the
interpreter loop, NBody had two stable modes about 10% apart, and a change to an
early file in `vm/` could shift the hot functions between them without altering a
single executed instruction. The current loop shows less of it: a sweep of seven
layouts (linux/amd64, Go 1.27) moved the best time of NBody by about 3% and of
BinaryTrees by about 5%, which is no more than its run-to-run noise. Compiler
upgrades and further changes to the loop can bring the effect back.

Pinning (`taskset` + a fixed `GOMAXPROCS`) removes thermal noise but does *not*
remove this. `benchstat` will happily report `p=0.000` on the artifact.

Before crediting a change with a small sec/op win on these two:

1. Check whether the machine code even changed:
   `go tool nm -size ./bench.test | grep -E 'vm\.\(\*VM\)\.(execute|call|doCall|arith)$'`
   Identical sizes across the two builds means identical code, so any delta is
   placement.
2. Run a **pad sweep** control. Insert an inert, never-executed function into an
   early file of the `vm` package (`vm/function.go` works; files that sort after
   `vm_exec.go`, such as `vm_upvalue.go`, shift nothing) and rebuild at several
   pad sizes. If the *unmodified* baseline reaches the "optimized" time, the win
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

- `allocs/op` and `B/op` are deterministic and reproduce exactly. Prefer them.
- A sec/op delta is credible when it tracks a real allocation change *and*
  reproduces on both the `master` (5.5) and `lua_5_4_8` branches, whose diverged
  VM cores give different code layouts.

## Benchmark Helpers

A Go benchmark can give its script a `bench` table by calling
`registerBenchHelpers` on the VM. No script in the suite uses it at present:

- `bench.gc()` - force a Go GC cycle
- `bench.consume(value)` - prevent dead-code elimination

It is not part of the standard library and only exists in the benchmark harness.

## Tips

- Close other workloads when benchmarking for stable results.
- Use `-benchtime=3s` for longer runs if results are noisy.
- Use `-run=^$` to skip unit tests: `go test -run=^$ -bench=. -benchmem ./bench/`
- Pin to a single CPU for less variance: `GOMAXPROCS=1 go test -bench=. ./bench/`
