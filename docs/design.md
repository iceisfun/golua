# Design Exceptions and Rationale

This document describes intentional differences between GoLua and the reference C Lua 5.4 implementation, with rationale for each decision.

## Garbage Collector

**Difference:** GoLua delegates garbage collection entirely to Go's runtime GC. The `collectgarbage()` function is implemented but does not provide deterministic step/generational behavior.

**What works:**
- `collectgarbage("collect")` triggers `runtime.GC()`
- `collectgarbage("count")` returns approximate memory usage via `runtime.MemStats`
- `collectgarbage("stop")`, `collectgarbage("restart")`, `collectgarbage("incremental")`, `collectgarbage("generational")` are accepted without error
- Weak tables (`__mode = "k"`, `"v"`, `"kv"`) are supported via Go weak pointers

**What differs:**
- Exact finalization timing is non-deterministic
- `collectgarbage("step")` does not provide fine-grained control
- Tests that depend on specific GC ordering or finalization counts may not pass
- `__gc` metamethods are supported, but they run only inside a `collectgarbage` call or on the `Limits.GCStepInterval` schedule, once Go's GC has found the object unreachable. Finalizers still pending when the host calls `VM.Close` are dropped

**Rationale:** Go manages memory through its own garbage collector. Implementing a separate allocator and GC would add enormous complexity for minimal practical benefit. Memory is reclaimed whether or not a script calls `collectgarbage`; scripts that need deterministic cleanup should use `<close>` variables.

## Provider Architecture

**Difference:** GoLua uses provider interfaces rather than direct OS/filesystem access. The VM starts sandboxed with no host access.

**C Lua behavior:** Links directly against libc for file I/O, OS functions, and `loadlib`.

**GoLua behavior:** Each capability is opt-in:
- `LuaCodeProvider` — controls `dofile`, `loadfile`, `require` file searching
- `LuaIoProvider` — controls all `io.*` operations (`io.popen` also needs `LuaProcessProvider`), `os.remove`, `os.rename`, `os.tmpname`
- `LuaOsProvider` — controls `os.clock`, `os.time`, `os.date`, `os.getenv`
- `LuaExecProvider` — controls `os.execute`
- `LuaExitHandler` — controls `os.exit`
- `LuaDebugProvider` — gates individual debug library capabilities
- `LuaProcessProvider` — controls `exec.run`, `exec.spawn`, `exec.run_shell` (extension) and `io.popen`
- `LuaChanProvider` — Go↔Lua channel communication (extension)
- `LuaTimeProvider` — millisecond timing (extension)
- `LuaPrintProvider` — `print()`/`warn()` output routing
- `LuaLoadLibProvider` — controls `package.loadlib` for host-defined native modules

**Rationale:** Embedding Lua in Go applications requires control over side effects. The provider model enables sandboxing, testability, and clean separation between the interpreter and the host environment.

## Context Threading

**Design:** All provider interface methods receive a `context.Context` as their first parameter. The VM stores a context internally (defaulting to `context.Background()` when created with `New()`), and stdlib functions pass `v.Context()` through to provider calls.

**Flow:** `context.Context` → `VM.SetContext()` → Lua call → native stdlib function → `provider.Method(ctx, ...)`

This allows Go code embedding GoLua to propagate cancellation and deadlines through the entire call chain. A caller can set a context with a timeout on the VM, and any provider method (file I/O, OS operations, process execution) can observe that cancellation. The built-in file providers do not: a blocking read is not interrupted.

**Lifecycle hooks:** Providers may optionally implement `Initializable` (setup) and `Shutdownable` (teardown) interfaces via type assertion, enabling resource management tied to the VM lifecycle.

**Rationale:** Go's `context.Context` is the standard mechanism for cancellation and deadline propagation. Threading it through providers gives embedders control over long-running or blocking operations without requiring Lua code awareness.

## No C Module Loading

**Difference:** `require` does not load C shared objects (`.so`/`.dll`). The C file searcher always returns "not found".

**Rationale:** GoLua is pure Go with no cgo dependency. Loading C shared libraries would require cgo and would undermine the sandbox model. Lua modules (`.lua` files) are fully supported via `LuaCodeProvider`.

## Binary Chunk Loading

**Behavior:** `string.dump()` writes Lua 5.4 binary chunks, and `load()`, `loadfile()`, and `dofile()` load them. Chunks are interchangeable with PUC-Rio Lua 5.4 in both directions. The `mode` parameter (`"b"`, `"t"`, `"bt"`) controls whether binary, text, or both are accepted, matching Lua 5.4 semantics.

**Implementation:** `compiler/undump.go` implements the deserializer. Header fields (version, format, sizes, endianness) are validated before loading. As in reference Lua there is no bytecode verifier, so only load binary chunks you trust.

The compiler and VM use an instruction encoding that differs from PUC-Rio Lua's in a few places. `compiler/chunk_code.go` translates between the two when a chunk is written or read. GoLua releases up to v1.1.1 wrote their own encoding under the same header, and cannot run the chunks written now. The loader tells the two apart by the instructions themselves: every one that is encoded differently is also recognizably from one compiler or the other. A chunk with instructions from both is rejected, and one with neither means the same in both encodings.

## UTF-8 Extended Range

**Behavior:** The `utf8` library supports both strict and lax modes, matching Lua 5.4:

- **Strict mode** (default) validates standard Unicode (U+0000 to U+10FFFF) using Go's `unicode/utf8` package.
- **Lax mode** accepts the full extended range (up to 0x7FFFFFFF) using custom `appendExtendedUTF8`/`decodeExtendedUTF8` codecs that produce 1–6 byte sequences per RFC 2279.
- `utf8.char` always supports the full extended range regardless of mode.

See [docs/utf8.md](utf8.md) for the full analysis.

## Table Iteration Order

**Difference:** `next()`/`pairs()` iteration over tables is deterministic: the array part first, then the other keys in insertion order, except that a key added after a removal may take the removed key's place. C Lua uses hash table order, which is deterministic but not insertion-ordered.

**Rationale:** Go's `map` type has randomized iteration. GoLua uses an ordered keys slice to ensure reproducible behavior across runs. This is stricter than Lua's guarantee (Lua only promises that all keys are visited) but never breaks correct Lua programs.

## Debug Hook Instruction Counts

**Difference:** Count hook instruction counts may differ from reference Lua, for example for generic `for` loops.

**Rationale:** The GoLua compiler does not emit exactly the instruction sequence C Lua's compiler does. This affects only instruction counting in debug hooks, not program semantics.

## Coroutine Thread Type

**Difference:** Coroutine threads are represented as tables with an `IsThread()` flag, rather than as a distinct type. `type()` returns `"thread"` for coroutine objects.

**Rationale:** The `LuaTable` interface is GoLua's universal container. Representing threads as tables with a flag avoids adding a separate type to the value system while maintaining correct `type()` behavior.

## math.random Isolation

**Behavior:** Each VM has its own independent random state, as each `lua_State` has in Lua 5.4. `math.randomseed()` in one VM does not affect others. The generator is Lua 5.4's xoshiro256**, so the same seed gives the same sequence as reference Lua.

**Rationale:** Per-VM isolation prevents cross-contamination in multi-VM environments, which is the common embedding pattern in Go applications.

## Non-Standard Extensions

GoLua includes several extensions not present in standard Lua:

| Extension | Description |
| --------- | ----------- |
| `global`  | Experimental Lua 5.5 `global` statement; `global` stays an ordinary name everywhere else |
| `glob`    | Go-style case-insensitive pattern matching |
| `chan`     | Go↔Lua channel-based message passing |
| `time`    | Millisecond-precision timing and periodic triggers |
| `exec`    | Process execution with streaming I/O and spawn |
| `http`    | HTTP client (separate package `stdlib/http`) |
| `0b101`   | Binary integer literals (see [wontfix/binary-integer-literals](../wontfix/binary-integer-literals/)) |
| `debug.stackdepth`, `debug.where` | Current call depth; source and line of a stack level |
| `_lastoutput`, `_outputlines` | Read captured `print()` output (see [output_capture.md](output_capture.md)) |
| `bit32`   | Lua 5.2 compatibility library (deprecated in Lua 5.3+) |

`chan`, `time` and `exec` are absent until their provider is set, `debug.*` until a debug provider is, and `http` until the host opens it. The others are always present.
