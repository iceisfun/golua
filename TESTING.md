# GoLua Test Guide

## Test Categories

### 1. Integration Tests (`tests/test_*.lua`)

Full Lua programs that use `assert()` to validate behavior. Run with the full stdlib. Files prefixed `broken_` are skipped as known failures.

```bash
go test ./tests -run TestLuaFiles -v
```

### 2. Broken Tests (`tests/broken_*.lua`)

Known failures or missing features. Automatically skipped. Currently only
`broken_weak_tables.lua`, which depends on Go GC timing (see
[`wontfix/weak-tables-and-gc`](wontfix/weak-tables-and-gc/)).

### 3. Stdlib Tests (`tests/stdlib/*.lua`)

Regression tests for standard library functions. Each file focuses on one module or function group.

```bash
go test ./tests -run TestStdlib -v
```

Files named `test_heavy_*` use a lot of memory and CPU and are skipped unless
the `-full` flag is given: `go test ./tests -full`.

### 4. Stress Tests (`tests/stress/*.lua`)

Workload and performance stability tests for tables, loops, and allocations.

```bash
go test ./tests -run TestStress -v
```

### 5. Doctests (`tests/doctest/*.lua`)

Output-driven tests using `-->` directives to specify expected `print()` output:

```lua
print(1 + 2)
--> =3

print(type({}))
--> =table

print(tostring(1/0))
--> ~inf
```

Directive syntax:
- `-->` or `--> =text` — exact match
- `--> ~pattern` — regex match

The doctest harness provides:
- **Timeout**: 10s default, context-based cancellation
- **VM Limits**: MaxCallDepth=200, MaxStackSlots=10000, MaxInstructions=10M, MaxMetaDepth=200
- **Panic Recovery**: classifies results as success, Lua error, VM panic (bug), or timeout
- **Helper functions**: `doctest.*` table (see below)

```bash
go test ./tests -run TestDoctest -v
```

### 6. VM Unit Tests (`vm/*_test.go`)

Go-level tests for VM internals (opcodes, metamethods, limits). Tests in `package vm` cannot import `stdlib` due to the circular dependency — use inline native functions, or put the test in `package vm_test`.

```bash
go test ./vm -v
```

### 7. Edge Tests (`tests/edge_test.go`)

Go-level integration tests that exercise specific edge cases.

### 8. Proposed Tests (`proposed_tests/*.lua`)

Staging area for new tests before promotion to `tests/doctest/`. The directory is not checked in; create it to use it, otherwise the test is skipped. Run with the doctest harness.

```bash
go test ./tests -run TestProposed -v
```

### 9. Embedding, concurrency, and soak tests (root `*_test.go`, mostly `package golua_test`)

Property/stress tests for the Go-specific surfaces that have no PUC-Lua
equivalent (so they use invariants, not differential comparison):

- `embed_api_test.go` — Go↔Lua value-marshaling round-trips, native-function
  calling conventions, calling Lua from Go, and the API-level sandbox guarantee
  (a panicking Go native is a catchable Lua error).
- `concurrency_race_test.go` — many VMs, a shared read-only proto, and channels
  run concurrently. **Run under the race detector** for full value:
  ```bash
  go test . -run 'TestConcurrent|TestEmbed' -race
  ```
- `coroutine_lifecycle_test.go` — pins that completed/closed coroutines reap
  their goroutine (and records the abandoned-suspended leak; see
  `wontfix/coroutine-goroutine-leak`).
- `soak_test.go` — endurance tests, **gated** so they don't run by default. Each
  runs a workload hard for a duration (default 10m) checking a stability
  invariant (determinism / heap-bound / goroutine-bound):
  ```bash
  GOLUA_SOAK=1 GOLUA_SOAK_DURATION=2m go test -run TestSoak -timeout 0 .
  ```

### 10. Official Lua test suite (`tests/official_suite_test.go`)

Runs the upstream Lua 5.5.0 test files, which are not checked in. Point
`GOLUA_LUA55_TESTS` at the directory that holds them; without it the test
is skipped. See
[docs/official_test_suite.md](docs/official_test_suite.md).

```bash
GOLUA_LUA55_TESTS=/path/to/lua-5.5.0-tests go test ./tests -run TestOfficialSuite -v
```

## Doctest Helper Functions

Available as the `doctest` global table in all doctest and proposed test files:

| Function | Description |
|----------|-------------|
| `doctest.assert(cond, msg?)` | Fail if `cond` is falsy |
| `doctest.fail(msg)` | Unconditional failure |
| `doctest.expect_error(fn)` | Call `fn()`; fail if no error; return error value |
| `doctest.expect_equal(a, b)` | Fail if `a ~= b` (uses Lua equality) |
| `doctest.expect_type(val, name)` | Fail if `type(val) ~= name` |
| `doctest.set_timeout(seconds)` | Lower the execution timeout (cannot raise) |

## Running All Tests

```bash
go test ./... -count=1
```

## Running Individual Lua Scripts

The CLI supports a `--test` flag for running individual Lua files with testing infrastructure:

```bash
go run ./cmd/lua --test script.lua
```

`--test` enables:
- `DefaultOsProvider` (`os` without `execute` and `exit`)
- `DefaultDebugProvider` (full debug library)
- `JailedIoProvider` rooted at the script's directory
- `DirCodeProvider` rooted at the working directory (enables `require` and `dofile`)

Without `--test`, the CLI uses its normal environment instead:
- `DefaultOsProvider`
- `FullIoProvider` rooted at the script's directory
- `DefaultExecProvider`
- `DefaultProcessProvider` (`io.popen` and `exec`)
- `DefaultExitHandler`
- `DefaultDebugProvider`
- `DirCodeProvider` rooted at the working directory

## Conformance Status

The imported conformance tests in `tests/` pass; the files of the official suite
that do not run clean are listed in
[docs/official_test_suite.md](docs/official_test_suite.md). Beyond the in-tree
suite, behavior is compared with the reference interpreters (`lua5.5.0` on
`master`, `lua5.4.8` on `lua_5_4_8`) by the differential / property-based
finders in the sibling [`golua-conformance`](https://github.com/iceisfun/golua-conformance)
repo (pack / pattern / format / coercion / math / date / utf8 / coroutine /
pairs / compiler-limit / debug grinders, plus oracle-free sandbox and bytecode
robustness fuzzers and a semantic program generator). Each divergence those
tools find is pinned here as a doctest or Go test; the small set of *intentional*
divergences is documented in [`wontfix/`](wontfix/).

## Adding New Tests

Preferred approaches for new tests:

1. **Doctests** (`tests/doctest/*.lua`) — best for testing observable behavior via `print()` output. Use `-->` directives for expected output.
2. **Stdlib tests** (`tests/stdlib/test_*.lua`) — best for regression tests using `assert()`. One file per module or feature.
3. **Go tests** (`vm/*_test.go`, `tests/edge_test.go`) — best for testing VM internals or edge cases that need Go-level control.

For bug fixes, the recommended workflow is:
1. Write a failing test that reproduces the bug
2. Verify the test fails
3. Fix the bug
4. Verify against the reference Lua of the branch (`lua5.5.0` on `master`, `lua5.4.8` on `lua_5_4_8`) if applicable
