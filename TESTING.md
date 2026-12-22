# GoLua Test Guide

## Test Categories

### 1. Integration Tests (`tests/test_*.lua`)

Full Lua programs that use `assert()` to validate behavior. Run with the full stdlib. Files prefixed `broken_` are skipped as known failures. Files prefixed `test_heavy_` need a lot of memory and CPU and run only with the `-full` flag.

```bash
go test ./tests -run TestLuaFiles -v
go test ./tests -run TestLuaFiles -v -full   # include the heavy tests
```

### 2. Broken Tests (`tests/broken_*.lua`, `tests/broken/`)

Known failures or missing features. Automatically skipped. There are none at present, and neither the files nor the directory exist.

### 3. Stdlib Tests (`tests/stdlib/*.lua`)

Regression tests for standard library functions. Each file focuses on one module or function group.

```bash
go test ./tests -run TestStdlib -v
```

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

Directives are matched against the output lines in order, and every output line needs one.

The doctest harness provides:
- **Timeout**: 10s default, context-based cancellation
- **VM Limits**: MaxCallDepth=200, MaxStackSlots=10000, MaxInstructions=10M, MaxMetaDepth=200
- **Panic Recovery**: classifies results as success, Lua error, VM panic (bug), or timeout
- **Helper functions**: `doctest.*` table (see below)

```bash
go test ./tests -run TestDoctest -v
```

### 6. VM Unit Tests (`vm/*_test.go`)

Go-level tests for VM internals (opcodes, metamethods, limits). Cannot import `stdlib` due to circular dependency — use inline native functions instead.

```bash
go test ./vm -v
```

### 7. Edge Tests (`tests/edge_test.go`)

Go-level integration tests that exercise specific edge cases.

### 8. Root Tests (`*_test.go` in the repository root)

Go-level tests of the public API and of providers, coroutines, error lines and concurrency, using the full stdlib. Other packages have their own `*_test.go` files.

```bash
go test . -v
go test -race .
```

### 9. Proposed Tests (`proposed_tests/*.lua`)

Staging area for new tests before promotion to `tests/doctest/`. The directory is ignored by git and does not exist in a fresh checkout; the test is then skipped. Run with the doctest harness.

```bash
go test ./tests -run TestProposed -v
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
- `DefaultOsProvider`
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

All imported Lua 5.4 conformance tests pass. They live in `tests/` and `tests/stdlib/`. The intentional divergences from reference Lua are listed under Limitations in the [README](README.md#limitations) and in [`wontfix/`](wontfix/).

## Adding New Tests

Preferred approaches for new tests:

1. **Doctests** (`tests/doctest/*.lua`) — best for testing observable behavior via `print()` output. Use `-->` directives for expected output.
2. **Stdlib tests** (`tests/stdlib/test_*.lua`) — best for regression tests using `assert()`. One file per module or feature.
3. **Go tests** (`vm/*_test.go`, `tests/edge_test.go`) — best for testing VM internals or edge cases that need Go-level control.

For bug fixes, the recommended workflow is:
1. Write a failing test that reproduces the bug
2. Verify the test fails
3. Fix the bug
4. Verify against reference Lua 5.4.8 if applicable
