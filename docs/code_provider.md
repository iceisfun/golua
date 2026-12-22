# Code Provider

The `LuaCodeProvider` interface controls what Lua scripts can load via `dofile()`, `loadfile()`, and `require`. Without a code provider, `dofile` and `loadfile` are unavailable and `require` finds only preloaded modules.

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

Resolves a chunk name to a chunk. Returns its bytes (source code, or a binary chunk from `string.dump` or `luac` 5.4), a display name for error messages, and an error if the chunk cannot be found.

The `caller` argument provides the requesting script's name, VM ID, and call depth for audit logging or access control. The name and ID are the ones the host set with `v.SetChunkName` and `v.SetVMID`; both are empty otherwise.

### Capabilities

Controls which loading functions are registered when `stdlib.Open` runs:

- `AllowDofile` — registers `dofile()`
- `AllowLoadfile` — registers `loadfile()`

`load()` is always available (loads from strings, not files).

The `require` module searcher uses `LoadChunk` to find Lua modules. If no code provider is set, only modules in `package.loaded` and `package.preload` are found.

## Default Implementation: DirCodeProvider

```go
provider := vm.NewDirCodeProvider("/app/scripts", vm.LuaLoaderCaps{
    AllowDofile:   true,
    AllowLoadfile: true,
})
```

`DirCodeProvider` loads files from a root directory. A name, relative or absolute, must resolve inside the root with symlinks followed; anything else is refused with "access denied". The OS temp directory is not loadable. The one exception is a name returned by `os.tmpname`, which lives in a private directory of the process, so a script can write a chunk there and load it back. An empty root admits nothing.

`provider.AllowRoot(dir)` admits another directory. Call it before handing the provider to a VM; `AllowRoot("/")` lifts the confinement.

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
- `DirCodeProvider` confines access to its root directories. The confinement is best effort, not a security boundary for hostile code
- Custom providers can implement any access policy (allowlists, audit logging, rate limiting)
