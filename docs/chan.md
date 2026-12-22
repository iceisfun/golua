# Chan Provider

The `LuaChanProvider` interface controls the `chan` module for Go-to-Lua message passing. Without a chan provider, the `chan` table is absent (`chan == nil`).

## Quick Start

```go
provider := vm.NewDefaultChanProvider()
events := provider.NewChannel(context.Background(), 0) // unbuffered

v := vm.New()
if err := v.SetChanProvider(provider); err != nil {
    log.Fatal(err)
}
stdlib.Open(v)

v.SetGlobal("events", stdlib.WrapChannel(v, events))
```

Or use the convenience function:

```go
v := vm.New()
stdlib.ProvideChan(v) // sets provider and opens module
```

`WrapChannel` reads the capabilities from the VM's provider at the time of the call, so set the provider first. On a VM without one it uses the provider that created the channel.

## Interface

```go
type LuaChanProvider interface {
    NewChannel(ctx context.Context, size int) *LuaChannel
    Capabilities(ctx context.Context) LuaChanCaps
}

type LuaChanCaps struct {
    AllowSend    bool
    AllowRecv    bool
    AllowClose   bool
    AllowSelect  bool
    AllowTrySend bool
    AllowTryRecv bool
}
```

### LuaChannel

Channels are created by the provider and can be used from both Go and Lua:

```go
// Go side
ch := provider.NewChannel(ctx, 1)
ch.Send(ctx, vm.NewString("hello"))
val, ok, err := ch.Recv(ctx)

// Non-blocking
sent := ch.TrySend(vm.NewString("data"))
val, ok, received := ch.TryRecv()

ch.Close()
```

`Send` returns `vm.ErrClosedChannel` if the channel is or becomes closed, `TrySend` returns `false`, and a second `Close` returns an error. None of them panics.

## Lua API

| Function | Description |
|----------|-------------|
| `chan.make(size?)` | Create a new channel (0 = unbuffered) |
| `chan.select(ch1, ..., timeout?)` | Receive from any ready channel; returns `idx, val, ok` |
| `ch:send(val)` | Blocking send; raises `send on closed channel` if the channel is or becomes closed |
| `ch:recv()` | Blocking receive; returns `val, ok` |
| `ch:close()` | Close the channel; raises an error if it is already closed |
| `ch:try_send(val)` | Non-blocking send; returns `bool` (`false` on a closed channel) |
| `ch:try_recv()` | Non-blocking receive; returns `val, ok, received` |

`chan.select` returns a 1-based index of the channel that fired, or `0` on timeout. The timeout is in seconds and must be a non-negative number; a timeout too long for a Go `time.Duration`, such as `math.huge`, waits about 292 years. Blocking operations respect context cancellation and then raise `interrupted`.

## Default Implementation

```go
provider := vm.NewDefaultChanProvider()
```

All capabilities enabled. Channels use Go's native `chan` type. Each channel gets a unique auto-incrementing ID.

## Security

- Without a provider, `chan` does not exist. The host can still pass a channel to
  the script with `stdlib.WrapChannel`; the handle then offers the operations
  allowed by the provider that created the channel
- Capabilities independently gate each operation
- Channels from different providers are rejected by `chan.select` (VM boundary safety)
- Values are passed as they are, not copied: a table sent to another VM is then shared by both, and tables are not safe for concurrent use. Between VMs on different goroutines, send strings, numbers and booleans, or stop using a table once it is sent
