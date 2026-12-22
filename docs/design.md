# Design Exceptions and Rationale

This document describes intentional differences between GoLua and the reference C Lua 5.5 implementation, with rationale for each decision.

## Garbage Collector

**Difference:** GoLua delegates garbage collection entirely to Go's runtime GC. The `collectgarbage()` function is implemented but does not provide deterministic step/generational behavior.

**What works:**
- `collectgarbage("collect")` triggers `runtime.GC()` (rate-limited if `Limits.MinGCInterval` is set)
- `collectgarbage("count")` returns the heap size of the whole Go process, not of this VM, via `runtime.MemStats`
- `collectgarbage("stop")`, `collectgarbage("restart")`, `collectgarbage("incremental")`, `collectgarbage("generational")` are accepted without error but do not affect Go's collector
- Weak tables (`__mode = "k"`, `"v"`, `"kv"`) are supported via Go weak pointers

**What differs:**
- Exact finalization timing is non-deterministic
- `collectgarbage("step")` does not provide fine-grained control
- Tests that depend on specific GC ordering or finalization counts may not pass
- `__gc` metamethods are supported, but they run only during a `collectgarbage()` or `collectgarbage("step")` call, or at the periodic collections of `Limits.GCStepInterval`. Allocation alone never runs them
- `VM.Close` discards finalizers that have not run, where C Lua's `lua_close` calls them. Use `<close>` variables for cleanup that has to happen

**Rationale:** Go manages memory through its own garbage collector. Implementing a separate allocator and GC would add enormous complexity for minimal practical benefit. See [`wontfix/weak-tables-and-gc`](../wontfix/weak-tables-and-gc/).

## Provider Architecture

**Difference:** GoLua uses provider interfaces rather than direct OS/filesystem access. The VM starts with no host access beyond the output of `print` and `warn`.

**C Lua behavior:** Links directly against libc for file I/O, OS functions, and `loadlib`.

**GoLua behavior:** Each capability is opt-in:
- `LuaCodeProvider` — controls `dofile`, `loadfile`, `require` file searching
- `LuaIoProvider` — controls all `io.*` operations, `os.remove`, `os.rename`, `os.tmpname`
- `LuaOsProvider` — controls `os.clock`, `os.time`, `os.date`, `os.getenv`
- `LuaExecProvider` — controls `os.execute`
- `LuaExitHandler` — controls `os.exit`
- `LuaDebugProvider` — gates individual debug library capabilities
- `LuaProcessProvider` — controls `exec.run`, `exec.spawn`, `exec.run_shell` (extension), and `io.popen` together with `LuaIoProvider`
- `LuaChanProvider` — Go↔Lua channel communication (extension)
- `LuaTimeProvider` — millisecond timing (extension)
- `LuaPrintProvider` — `print()`/`warn()` output routing
- `LuaLoadLibProvider` — controls `package.loadlib` for host-defined native modules

**Rationale:** Embedding Lua in Go applications requires control over side effects. The provider model enables sandboxing, testability, and clean separation between the interpreter and the host environment. The directory jails of the default providers and the VM's `Limits` are best effort; they are not a security boundary for hostile code.

## Context Threading

**Design:** All provider interface methods receive a `context.Context` as their first parameter. The VM stores a context internally (defaulting to `context.Background()` when created with `New()`), and stdlib functions pass `v.Context()` through to provider calls.

**Flow:** `context.Context` → `VM.SetContext()` → Lua call → native stdlib function → `provider.Method(ctx, ...)`

This allows Go code embedding GoLua to propagate cancellation and deadlines through the entire call chain. A caller can set a context with a timeout on the VM, and any provider method (file I/O, OS operations, process execution) can observe that cancellation. The VM itself also checks the context, at loop back-edges and calls, and stops the script with an `execution interrupted` error.

**Coroutines:** A coroutine runs under the context and `Limits` of the VM that resumes it, so `SetContext` and `SetLimits` reach existing coroutines from their next resume on. The `MaxInstructions` budget is shared by a VM and all its coroutines.

**Terminate:** `VM.Terminate()` stops a running VM like a cancelled context does. Unlike `SetContext` it may be called from another goroutine, and it cannot be undone.

**Lifecycle hooks:** Providers may optionally implement `Initializable` (setup) and `Shutdownable` (teardown) interfaces via type assertion, enabling resource management tied to the VM lifecycle.

**Rationale:** Go's `context.Context` is the standard mechanism for cancellation and deadline propagation. Threading it through providers gives embedders control over long-running or blocking operations without requiring Lua code awareness.

## No C Module Loading

**Difference:** `require` does not load C shared objects (`.so`/`.dll`). The C file searcher always returns "not found".

**Rationale:** GoLua is pure Go with no cgo dependency. Loading C shared libraries would require cgo and would undermine the sandbox model. Lua modules (`.lua` files) are fully supported via `LuaCodeProvider`.

## Binary Chunk Loading

**Behavior:** `string.dump()` produces Lua 5.5 format bytecode, and `load()`, `loadfile()`, `dofile()`, and `require` can load binary chunks, including those compiled by reference `luac` 5.5. Reference Lua 5.5 runs the chunks GoLua dumps as well. The `mode` parameter (`"b"`, `"t"`, `"bt"`) controls whether binary, text, or both are accepted, matching Lua 5.5 semantics.

**Implementation:** `compiler/undump.go` implements a full Lua 5.5 binary chunk deserializer. Header fields (version, format, sizes, endianness) are validated before loading. As in reference Lua the instructions are not verified, so load binary chunks only from a source you trust (see [`wontfix/untrusted-binary-chunks`](../wontfix/untrusted-binary-chunks/)).

## UTF-8 Extended Range

**Behavior:** The `utf8` library supports both strict and lax modes, matching Lua 5.5:

- **Strict mode** (default) validates standard Unicode (U+0000 to U+10FFFF) using Go's `unicode/utf8` package.
- **Lax mode** accepts the full extended range (up to 0x7FFFFFFF) using custom `appendExtendedUTF8`/`decodeExtendedUTF8` codecs that produce 1–6 byte sequences per RFC 2279.
- `utf8.char` always supports the full extended range regardless of mode.

See [docs/utf8.md](utf8.md) for the full analysis.

## Table Iteration Order

**Difference:** `next()`/`pairs()` iteration over tables is deterministic: first the array part, then the other keys in insertion order. A key added after others were removed may take the place of a removed one. C Lua uses hash table order, which for string keys varies from one run to the next.

**Rationale:** Go's `map` type has randomized iteration. GoLua uses an ordered keys slice to ensure reproducible behavior across runs. This is stricter than Lua's guarantee (Lua only promises that all keys are visited), and portable scripts should not rely on it.

## Debug Hook Instruction Counts

**Difference:** Count hook instruction counts may be higher than in reference Lua.

**Rationale:** GoLua's compiler does not always choose the same instructions as C Lua's. In particular it loads the constant operand of most arithmetic and bitwise operations, such as `x * 2`, into a register first, where C Lua uses an instruction with a constant operand. This affects only instruction counting in debug hooks, not program semantics.

## Coroutine Thread Type

**Difference:** Coroutine threads are represented as tables with an `IsThread()` flag, rather than as a distinct type. `type()` returns `"thread"` for coroutine objects.

**Rationale:** The `LuaTable` interface is GoLua's universal container. Representing threads as tables with a flag avoids adding a separate type to the value system while maintaining correct `type()` behavior.

## math.random Isolation

**Behavior:** Each VM has its own independent random state. `math.randomseed()` in one VM does not affect others.

**C Lua behavior:** The same since Lua 5.4, which keeps the state per `lua_State`; earlier versions used the global state of C `rand()`/`srand()`. GoLua uses the same generator as Lua 5.5, so a given seed yields the same numbers.

**Rationale:** Per-VM isolation prevents cross-contamination in multi-VM environments, which is the common embedding pattern in Go applications.

## Non-Standard Extensions

GoLua includes several extensions not present in standard Lua:

| Extension | Description |
| --------- | ----------- |
| `glob`    | Go-style case-insensitive pattern matching |
| `chan`     | Go↔Lua channel-based message passing |
| `time`    | Millisecond-precision timing and periodic triggers |
| `exec`    | Process execution with streaming I/O and spawn |
| `http`    | HTTP client (separate module in `stdlib/http`) |
| `bit32`   | Lua 5.2 compatibility library (deprecated in Lua 5.3+) |
| `debug.stackdepth`, `debug.where` | Stack depth and source location queries |
| `_lastoutput`, `_outputlines` | Access to captured `print` output (see [output_capture.md](output_capture.md)) |
| `0b101`   | Binary integer literals (see [`wontfix/binary-integer-literals`](../wontfix/binary-integer-literals/)) |

`chan`, `time`, `exec` and `debug` are absent unless the host sets their provider, and `http` unless the host opens it. The others are always present.
