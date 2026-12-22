# Diagnostic Debug Example

This example demonstrates the capability-gated diagnostic debug provider.

**This is NOT the standard Lua debug library.** Only read-only diagnostic
functions are exposed.

## Supported Diagnostic Functions

| Function | Description |
|---|---|
| `debug.traceback([message [, level]])` | Returns a stack traceback string |
| `debug.stackdepth()` | Returns the current call stack depth |
| `debug.where([level])` | Returns source file and line number |

## Not Enabled

The example's provider leaves these capabilities off, so the functions are absent:

- `debug.sethook` / `debug.gethook` — no hook support
- `debug.getlocal` / `debug.setlocal` — no local variable access
- `debug.getupvalue` / `debug.setupvalue` — no upvalue mutation
- `debug.getinfo` — no full frame introspection
- `debug.setmetatable` — no metatable mutation via debug
- `debug.upvalueid` / `debug.upvaluejoin` — no upvalue identity

## Security

The debug table is **absent by default** (`debug == nil`). It only appears
when the host explicitly sets a `LuaDebugProvider` before calling `stdlib.Open()`.

## Interface

```go
type LuaDebugCaps struct {
    AllowTraceback  bool
    AllowStackDepth bool
    AllowWhere      bool
    // one field per debug function; see docs/debug_provider.md
}

type LuaDebugProvider interface {
    Capabilities(ctx context.Context) LuaDebugCaps
}
```

## Usage

```go
type diagnosticDebug struct{}

func (diagnosticDebug) Capabilities(ctx context.Context) vm.LuaDebugCaps {
    return vm.LuaDebugCaps{AllowTraceback: true, AllowStackDepth: true, AllowWhere: true}
}

v := vm.New()
if err := v.SetDebugProvider(diagnosticDebug{}); err != nil {
    log.Fatal(err)
}
stdlib.Open(v)
```

`vm.NewDefaultDebugProvider()` enables every capability, which gives a script
the debug library including hooks and local and upvalue mutation.

## Running

```bash
go run ./examples/debug
```
