# Exit Handler

The `LuaExitHandler` interface controls `os.exit()` behavior. Without both an exit handler and an OS provider with `AllowExit`, `os.exit` is unavailable.

## Quick Start

```go
v := vm.New()
if err := v.SetOsProvider(vm.NewDefaultOsProvider()); err != nil {
    log.Fatal(err)
}
if err := v.SetExitHandler(vm.NewDefaultExitHandler()); err != nil {
    log.Fatal(err)
}
stdlib.Open(v)
```

## Interface

```go
type LuaExitHandler interface {
    Exit(ctx context.Context, code int, close bool)
}
```

### Exit

Called when Lua executes `os.exit(code, close)`. The `close` parameter indicates whether Lua asked for its to-be-closed variables to be closed before exiting; `os.exit` has already closed them by then.

The handler decides what "exit" means for the host — it could stop the VM, terminate the process, or take any other action.

## Default Implementation

```go
handler := vm.NewDefaultExitHandler()
```

Panics with `*vm.LuaExitError`, a sentinel that propagates through `ProtectedCall` and is **not** caught by `pcall`/`xpcall`. This stops VM execution and lets the Go host recover the exit code.

The panic also leaves `v.Run` and `v.ProtectedCall`; it is **not** returned as their error. A host that uses the default handler has to `recover` it, or `os.exit` ends the process with a Go panic.

```go
type LuaExitError struct {
    Code int
}
```

### Recovering the exit code

```go
func runScript(v *vm.VM, proto *compiler.Proto) (code int, err error) {
    defer func() {
        if r := recover(); r != nil {
            exitErr, ok := r.(*vm.LuaExitError)
            if !ok {
                panic(r)
            }
            code = exitErr.Code
        }
    }()
    _, err = v.Run(proto)
    return 0, err
}
```

## Custom Implementation

```go
type LogOnlyExit struct{}

func (e *LogOnlyExit) Exit(ctx context.Context, code int, close bool) {
    log.Printf("lua requested exit with code %d", code)
    // Do not panic — script continues running
}
```

## Security

- Without a handler, `os.exit` does not exist
- The default handler stops the VM via panic; custom handlers can choose any behavior
- `LuaExitError` is not catchable by Lua's `pcall`/`xpcall`
