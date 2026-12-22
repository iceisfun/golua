# Code Provider

The `LuaCodeProvider` interface controls what Lua scripts can load via `dofile()`, `loadfile()`, and `require`. Without a code provider, `dofile` and `loadfile` do not exist and `require` finds only modules in `package.loaded` and `package.preload`.

## Quick Start

```go
v := vm.New()
if err := v.SetCodeProvider(vm.NewDirCodeProvider("/app/scripts", vm.LuaLoaderCaps{
    AllowDofile:   true,
    AllowLoadfile: true,
})); err != nil {
    log.Fatal(err)
}
stdlib.Open(v)
```

## Interface

```go
type LuaCodeProvider interface {
    LoadChunk(ctx context.Context, name string, caller *LuaCallerContext) (source []byte, chunkName string, err error)
    Capabilities(ctx context.Context) LuaLoaderCaps
}

type LuaLoaderCaps struct {
    AllowDofile   bool
    AllowLoadfile bool
}

type LuaCallerContext struct {
    ScriptName string
    VMID       string
    CallDepth  int
}
```

### LoadChunk

Resolves a chunk name to source code or a precompiled binary chunk. Returns the bytes, a chunk name for error messages (`"@" + name` for a file, as in reference Lua), and an error if the chunk cannot be found.

The `caller` argument provides the requesting script's name, VM ID, and call depth for audit logging or access control.

### Capabilities

Controls which loading functions are registered when `stdlib.Open` runs:

- `AllowDofile` — registers `dofile()`
- `AllowLoadfile` — registers `loadfile()`

`load()` is always available (loads from strings and reader functions, not files).

Called without a file name, `dofile()` and `loadfile()` read the host process's stdin, as in reference Lua. That does not go through the provider.

The `require` module searcher uses `LoadChunk` to find Lua modules, trying each template of `package.path` (default `?.lua;?/init.lua`). It does not depend on the two capabilities.

## Default Implementation: DirCodeProvider

```go
provider := vm.NewDirCodeProvider("/app/scripts", vm.LuaLoaderCaps{
    AllowDofile:   true,
    AllowLoadfile: true,
})
```

`DirCodeProvider` loads files from a root directory. A name, relative or absolute, is resolved with its symlinks and rejected if it ends up outside the root. The OS temp directory is not loadable; the one exception is a file at a name returned by `os.tmpname`, which lives in a private directory of this process. An empty root admits nothing.

`AllowRoot(dir)` widens the provider with another directory. Relative names keep resolving against the original root. Call it before handing the provider to a running VM.

## Custom Implementation

```go
type InMemoryLoader struct {
    files map[string]string
}

func (l *InMemoryLoader) LoadChunk(ctx context.Context, name string, caller *vm.LuaCallerContext) ([]byte, string, error) {
    src, ok := l.files[name]
    if !ok {
        return nil, "", fmt.Errorf("module %q not found", name)
    }
    return []byte(src), "@" + name, nil
}

func (l *InMemoryLoader) Capabilities(ctx context.Context) vm.LuaLoaderCaps {
    return vm.LuaLoaderCaps{AllowDofile: true, AllowLoadfile: true}
}
```

## Security

- Without a provider, `dofile` and `loadfile` do not exist
- Capabilities independently gate each function
- `DirCodeProvider` confines access to its root and any directory added with `AllowRoot`. This is best effort, not a security boundary for hostile code
- Custom providers can implement any access policy (allowlists, audit logging, rate limiting)
