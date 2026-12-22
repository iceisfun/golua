# IO Provider

The `LuaIoProvider` interface controls all `io.*` file operations, `os.remove`, `os.rename`, and `os.tmpname`. Without an IO provider, the `io` table is absent.

## Quick Start

```go
// Read-only, directory-confined
v := vm.New()
if err := v.SetIoProvider(vm.NewJailedIoProvider("/app/data")); err != nil {
    log.Fatal(err)
}
stdlib.Open(v)
```

```go
// Read-write access within a directory, plus stdin/stdout/stderr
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

The capabilities decide which functions `stdlib.Open` registers:

- `AllowRead` or `AllowWrite` — `io.open` and `io.lines`
- `AllowWrite` — `io.flush`

The other `io.*` functions are always registered, except that `io.popen` needs a [`LuaProcessProvider`](exec.md). Which modes and operations work is up to `Open`, `TmpFile` and the `LuaFile` implementation; the capabilities are not checked again on a call.

### LuaFile

File objects support Lua 5.5 read formats (`"a"`, `"l"`, `"L"`, `"n"`), byte reads, writing, seeking (`"set"`, `"cur"`, `"end"`), flushing, and buffering modes (`"no"`, `"full"`, `"line"`).

`IsStd` returns true for stdin/stdout/stderr handles (which Lua code cannot close: `io.stdout:close()` returns `nil` and an error message). `IsClosed` tracks whether `Close` has been called.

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
- `seek`, `setvbuf` and `flush` on a file return errors
- A name is resolved with its symlinks and refused if it ends up outside the root
- An empty root admits nothing

### FullIoProvider

```go
provider := vm.NewFullIoProvider("/app/data")
```

Full read-write access confined to a root directory:

- All standard modes: `"r"`, `"w"`, `"a"`, `"rb"`, `"wb"`, `"ab"`, `"r+"`, `"w+"`, `"a+"`
- Capabilities: `AllowRead=true, AllowWrite=true`
- `Stdin`/`Stdout`/`Stderr` return wrapped OS file handles
- Names are resolved with their symlinks and refused if they end up outside the root. The OS temp directory is not reachable
- An empty root means the working directory
- `TmpName` returns an unused name in a private temp directory of the process, which every `FullIoProvider`, `JailedIoProvider` and `DirCodeProvider` of that process admits
- `TmpFile` creates a temp file that is auto-removed on close
- `Remove` deletes files and empty directories
- `Rename` moves files within the jailed path
- Buffering modes supported: unbuffered, fully buffered, line-buffered

One provider can serve several VMs, on different goroutines too. They then share its standard streams.

### AllowRoot

Both providers have an `AllowRoot(dir)` method that adds another reachable directory. Relative names keep resolving against the original root. `AllowRoot("/")` lifts the restriction, as for a standalone interpreter. Call it before handing the provider to a running VM.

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
- `JailedIoProvider` offers read-only access within its root
- `FullIoProvider` confines reads and writes to its root and the names `os.tmpname` returns
- Confinement is best effort, not a security boundary for hostile code
- Of the two, only `FullIoProvider` exposes the host's stdin, stdout and stderr
