# Sandboxed Code Loading with LuaCodeProvider

Demonstrates how to control what Lua code can be loaded at runtime using `LuaCodeProvider`.

## Use Cases

- **Embedded scripts**: Store Lua scripts in your Go binary
- **Database-backed**: Load scripts from a database
- **Virtual filesystem**: Map script names to different sources
- **Allowlisting**: Restrict which scripts can be loaded
- **Audit logging**: Track what code is being loaded and by whom

## Run

```bash
go run ./examples/code_provider
```

## Output

```
=== Running with InMemoryProvider ===

[Provider] Loading 'utils.lua' (requested by: main.lua)
[Provider] Loading 'config.lua' (requested by: main.lua)
Config version:	1.0.0
Debug mode:	true
Double 21:	42
Greeting:	Hello, World
[Provider] Loading 'utils.lua' (requested by: main.lua)
Loaded again:	20

=== Running with RestrictedProvider ===

[Provider] Loading 'utils.lua' (requested by: restricted.lua)
Utils loaded:	10
Expected error:	[string "restricted.lua"]:8: access denied: config.lua

=== Complete ===
```

## The LuaCodeProvider Interface

```go
type LuaCodeProvider interface {
    // LoadChunk resolves and returns Lua source code
    LoadChunk(ctx context.Context, name string, caller *LuaCallerContext) (source []byte, chunkName string, err error)

    // Capabilities declares what's allowed
    Capabilities(ctx context.Context) LuaLoaderCaps
}

type LuaCallerContext struct {
    ScriptName string // which script is requesting (see below)
    VMID       string // set by the host with v.SetVMID
    CallDepth  int    // call stack depth
}

type LuaLoaderCaps struct {
    AllowDofile   bool // enable dofile()
    AllowLoadfile bool // enable loadfile()
}
```

`require` also loads modules through `LoadChunk`, whatever the capability flags
say. `load` compiles a string the script already holds and does not call it.

`ScriptName` is the VM's current chunk name. `dofile` sets it while the loaded
chunk runs; for the chunk you start with `v.Run`, set it yourself with
`v.SetChunkName("main.lua")`, otherwise it is empty.

## Common Patterns

### In-Memory Scripts

```go
provider := NewInMemoryProvider()
provider.Add("module.lua", `return { foo = 42 }`)
if err := v.SetCodeProvider(provider); err != nil {
    log.Fatal(err)
}
```

### Filesystem with Restrictions

`vm.NewDirCodeProvider` loads files below one directory. Names that resolve
outside it, through `..` or a symlink, are refused:

```go
provider := vm.NewDirCodeProvider("/path/to/scripts", vm.LuaLoaderCaps{
    AllowDofile:   true,
    AllowLoadfile: true,
})
provider.AllowRoot("/path/to/shared") // optional: admit another directory
if err := v.SetCodeProvider(provider); err != nil {
    log.Fatal(err)
}
```

The check is best effort, not a security boundary for hostile code.

### Logging/Auditing

```go
type AuditProvider struct{ inner vm.LuaCodeProvider }

func (p *AuditProvider) Capabilities(ctx context.Context) vm.LuaLoaderCaps {
    return p.inner.Capabilities(ctx)
}

func (p *AuditProvider) LoadChunk(ctx context.Context, name string, caller *vm.LuaCallerContext) ([]byte, string, error) {
    log.Printf("AUDIT: %s loading %s at depth %d",
        caller.ScriptName, name, caller.CallDepth)
    return p.inner.LoadChunk(ctx, name, caller)
}
```
