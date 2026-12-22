# IO Provider

The `LuaIoProvider` interface controls all `io.*` file operations, `os.remove`, `os.rename`, and `os.tmpname`. Without an IO provider, the `io` table is absent.

`io.popen` also needs a `LuaProcessProvider` (see [exec.md](exec.md)); without one it is `nil`.

## Quick Start

```go
// Read-only, directory-confined
v := vm.New()
if err := v.SetIoProvider(vm.NewJailedIoProvider("/app/data")); err != nil {
    log.Fatal(err)
}
stdlib.Open(v)

// Full read-write access
v := vm.New()
if err := v.SetIoProvider(vm.NewFullIoProvider("/app/data")); err != nil {
    log.Fatal(err)
}
stdlib.Open(v)
```

## Interface

```go
type LuaIoProvider interface {
    Open(ctx context.Context, name string, mode string) (LuaFile, error)
    Capabilities(ctx context.Context) LuaIoCaps
    Stdin(ctx context.Context) LuaFile
    Stdout(ctx context.Context) LuaFile
    Stderr(ctx context.Context) LuaFile
    TmpName(ctx context.Context) (string, error)
    Remove(ctx context.Context, name string) error
    Rename(ctx context.Context, oldname, newname string) error
    TmpFile(ctx context.Context) (LuaFile, error)
}

type LuaIoCaps struct {
    AllowRead  bool
    AllowWrite bool
}

type LuaFile interface {
    Read(ctx context.Context, format string) (string, error)
    ReadBytes(ctx context.Context, n int) (string, error)
    Write(ctx context.Context, data string) error
    Seek(ctx context.Context, whence string, offset int64) (int64, error)
    Flush(ctx context.Context) error
    SetVBuf(ctx context.Context, mode string, size int) error
    Close(ctx context.Context) error
    IsClosed(ctx context.Context) bool
    IsStd(ctx context.Context) bool
}
```

### Capabilities

- `io.open` and `io.lines` are registered if `AllowRead` or `AllowWrite` is set
- `io.flush` is registered if `AllowWrite` is set

The other functions are always registered. The capabilities do not check the mode of an `Open` call: a read-only provider must refuse write modes itself, as `JailedIoProvider` does.

### LuaFile

File objects support Lua 5.4 read formats (`"a"`, `"l"`, `"L"`, `"n"`), byte reads, writing, seeking (`"set"`, `"cur"`, `"end"`), flushing, and buffering modes (`"no"`, `"full"`, `"line"`).

`IsStd` returns true for stdin/stdout/stderr handles (which cannot be closed by Lua code). `IsClosed` tracks whether `Close` has been called.

## Default Implementations

### JailedIoProvider

```go
provider := vm.NewJailedIoProvider("/app/data")
```

Read-only filesystem access confined to a single directory:

- Only `"r"` and `"rb"` modes allowed; write modes return an error
- Capabilities: `AllowRead=true, AllowWrite=false`
- `Stdin`/`Stdout`/`Stderr` return nil (no stdio)
- `TmpName`, `Remove`, `Rename`, `TmpFile` return errors
- Files support reading only; `seek`, `setvbuf` and `flush` return errors
- A name, relative or absolute, must resolve inside the root with symlinks followed; anything else is refused with "access denied"

### FullIoProvider

```go
provider := vm.NewFullIoProvider("/app/data")
```

Full read-write access confined to a root directory. Names are resolved as in `JailedIoProvider`. The OS temp directory is not reachable; `os.tmpname` names live in a private directory of the process, which is reachable. The provider has:

- All standard modes: `"r"`, `"w"`, `"a"`, `"rb"`, `"wb"`, `"ab"`, `"r+"`, `"w+"`, `"a+"`
- Capabilities: `AllowRead=true, AllowWrite=true`
- `Stdin`/`Stdout`/`Stderr` return wrapped OS file handles
- `TmpName` creates and removes a temp file in that private directory, returning the path
- `TmpFile` creates a temp file that is auto-removed on close
- `Remove` deletes files and empty directories
- `Rename` moves files within the jailed path
- Buffering modes supported: unbuffered, fully buffered, line-buffered

Both providers have `AllowRoot(dir)`, which admits another directory. Call it before handing the provider to a VM; `AllowRoot("/")` lifts the confinement. An empty root admits nothing.

## Custom Implementation

Implement `LuaIoProvider` and `LuaFile` to back `io.*` with any storage — embedded filesystems, database blobs, in-memory buffers, or network mounts.

```go
type EmbedIoProvider struct{ fsys fs.FS }

func (p *EmbedIoProvider) Open(ctx context.Context, name, mode string) (vm.LuaFile, error) { /* ... */ }
func (p *EmbedIoProvider) Capabilities(ctx context.Context) vm.LuaIoCaps {
    return vm.LuaIoCaps{AllowRead: true, AllowWrite: false}
}
func (p *EmbedIoProvider) Stdin(ctx context.Context) vm.LuaFile  { return nil }
func (p *EmbedIoProvider) Stdout(ctx context.Context) vm.LuaFile { return nil }
func (p *EmbedIoProvider) Stderr(ctx context.Context) vm.LuaFile { return nil }
func (p *EmbedIoProvider) TmpName(ctx context.Context) (string, error)           { return "", fmt.Errorf("unsupported") }
func (p *EmbedIoProvider) TmpFile(ctx context.Context) (vm.LuaFile, error)       { return nil, fmt.Errorf("unsupported") }
func (p *EmbedIoProvider) Remove(ctx context.Context, _ string) error            { return fmt.Errorf("unsupported") }
func (p *EmbedIoProvider) Rename(ctx context.Context, _, _ string) error         { return fmt.Errorf("unsupported") }
```

## Security

- Without a provider, `io.*` does not exist
- `JailedIoProvider` enforces read-only access and directory confinement
- `FullIoProvider` confines reads and writes to the root directory and the private directory of `os.tmpname`
- The confinement is best effort. It is not a security boundary for hostile code
- No stdio by default in library mode (the CLI provides stdio via its own environment)
