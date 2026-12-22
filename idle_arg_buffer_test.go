package golua_test

import (
	"context"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/iceisfun/golua/v2/compiler"
	"github.com/iceisfun/golua/v2/parser"
	"github.com/iceisfun/golua/v2/stdlib"
	"github.com/iceisfun/golua/v2/vm"
)

// heapInUse returns the size of the live heap.
func heapInUse() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// TestIdleVMsKeepNoArgBuffer checks that a VM that stops running gives up the
// buffer it keeps for the arguments of wide native calls. Each case is measured
// against itself with the arguments going to a Lua function, which grows the
// stack as much but uses no buffer.
func TestIdleVMsKeepNoArgBuffer(t *testing.T) {
	const (
		idle   = 8
		buffer = 60000 * 24 // smallest size of the buffer the calls below use
	)
	const prelude = `
local list = {}
for i = 1, 60000 do list[i] = i end
local function wide() TARGET(table.unpack(list)) end
local function each(f, after)
  for i = 1, 8 do
    local co = coroutine.create(f)
    keep[i] = co
    coroutine.resume(co)
    if after then after(co) end
  end
end
local closing = { __close = wide }
`
	run := func(t *testing.T, target, src string) int64 {
		block, err := parser.Parse("idle", "local TARGET = "+target+"\nkeep = {}"+prelude+src)
		if err != nil {
			t.Fatal(err)
		}
		proto, err := compiler.Compile("idle", block)
		if err != nil {
			t.Fatal(err)
		}
		before := heapInUse()
		inside := int64(-1)
		vms := make([]*vm.VM, 0, idle)
		n := 1
		if src == "wide()" {
			n = idle // the VMs themselves are what is idle
		}
		for range n {
			v := vm.New()
			stdlib.Open(v)
			v.SetGlobal("measure", vm.NewNativeFunc(func(*vm.VM) int {
				inside = heapInUse() - before
				return 0
			}))
			if _, err := v.Run(proto); err != nil {
				t.Fatal(err)
			}
			vms = append(vms, v)
		}
		if inside < 0 {
			inside = heapInUse() - before
		}
		runtime.KeepAlive(vms)
		return inside
	}

	for _, tc := range []struct{ name, src string }{
		{"yielded", "each(function() wide() coroutine.yield() end)"},
		{"yielded again", "each(function() coroutine.yield() wide() coroutine.yield() end, coroutine.resume)"},
		{"resuming another", `
local function nest(n)
  wide()
  if n == 0 then return measure() end
  assert(coroutine.resume(coroutine.create(nest), n - 1))
end
nest(8)`},
		{"dead by error", "each(function() wide() error('x') end)"},
		{"closed", "each(function() local c <close> = setmetatable({}, closing) coroutine.yield() end, coroutine.close)"},
		{"closed after an error", "each(function() local c <close> = setmetatable({}, closing) error('x') end, coroutine.close)"},
		{"returned to the host", "wide()"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := run(t, "function() end", tc.src)
			got := run(t, "math.max", tc.src)
			if extra := (got - base) / idle; extra > buffer/2 {
				t.Errorf("an idle VM retains %d KB more after a wide native call", extra>>10)
			}
		})
	}
}

// TestBlockedVMKeepsNoArgBuffer is the same for VMs waiting for a channel.
func TestBlockedVMKeepsNoArgBuffer(t *testing.T) {
	const (
		blocked = 8
		buffer  = 60000 * 24
	)
	// measure returns the heap retained by VMs blocked in wait after a call of
	// target, waiting a
	// while for it to come down to limit.
	measure := func(t *testing.T, target, wait string, limit int64) int64 {
		ctx, cancel := context.WithCancel(context.Background())
		var done, ready sync.WaitGroup
		defer done.Wait()
		defer cancel()
		before := heapInUse()
		src := "local target = " + target + `
local list = {}
for i = 1, 60000 do list[i] = i end
target(table.unpack(list))
local ch = chan.make()
ready()
` + wait
		for range blocked {
			done.Add(1)
			ready.Add(1)
			go func() {
				defer done.Done()
				// The wait ends with an error, when ctx is cancelled.
				runLuaWithChan(t, src, "blocked", ctx, vm.Limits{}, func(v *vm.VM) {
					v.SetGlobal("ready", vm.NewNativeFunc(func(*vm.VM) int {
						ready.Done()
						return 0
					}))
				})
			}()
		}
		ready.Wait()
		// The VMs are about to block, but nothing tells when they have.
		used := heapInUse() - before
		for deadline := time.Now().Add(2 * time.Second); used > limit && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
			used = heapInUse() - before
		}
		return used
	}

	for name, wait := range map[string]string{
		"recv":   "ch:recv()",
		"send":   "ch:send(1)",
		"select": "chan.select(ch)",
	} {
		t.Run(name, func(t *testing.T) {
			limit := measure(t, "function() end", wait, math.MaxInt64) + blocked*buffer/2
			if used := measure(t, "math.max", wait, limit); used > limit {
				t.Errorf("a blocked VM retains %d KB, want at most %d KB", used/blocked>>10, limit/blocked>>10)
			}
		})
	}
}
