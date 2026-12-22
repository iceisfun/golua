package stdlib_test

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/iceisfun/golua/v2/compiler"
	"github.com/iceisfun/golua/v2/parser"
	"github.com/iceisfun/golua/v2/stdlib"
	"github.com/iceisfun/golua/v2/vm"
)

func newProcessVM(t *testing.T, provider vm.LuaProcessProvider) *vm.VM {
	t.Helper()
	v := vm.New()
	v.SetIoProvider(vm.NewFullIoProvider(t.TempDir()))
	v.SetOsProvider(vm.NewDefaultOsProvider())
	v.SetExecProvider(vm.NewDefaultExecProvider())
	v.SetProcessProvider(provider)
	stdlib.Open(v)
	return v
}

// runProcessLua runs src and returns its results converted with tostring. It
// fails the test when the script takes longer than a hang would.
func runProcessLua(t *testing.T, v *vm.VM, src string) []string {
	t.Helper()
	block, err := parser.Parse("test", src)
	if err != nil {
		t.Fatal(err)
	}
	proto, err := compiler.Compile("test", block)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		vals []vm.Value
		err  error
	}
	ch := make(chan outcome, 1)
	go func() {
		vals, err := v.Run(proto)
		ch <- outcome{vals, err}
	}()
	select {
	case o := <-ch:
		if o.err != nil {
			t.Fatal(o.err)
		}
		out := make([]string, len(o.vals))
		for i, val := range o.vals {
			out[i] = vm.ValueToString(val)
		}
		return out
	case <-time.After(20 * time.Second):
		t.Fatal("script did not return")
		return nil
	}
}

func expectProcessLua(t *testing.T, src, want string) {
	t.Helper()
	v := newProcessVM(t, vm.NewDefaultProcessProvider())
	if got := strings.Join(runProcessLua(t, v, src), " "); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Closing a popen handle closes the pipe before waiting, so it neither waits
// for a command that writes forever nor for processes the command left behind.
func TestPopenCloseClosesPipeFirst(t *testing.T) {
	expectProcessLua(t, `
		local p = io.popen("trap '' PIPE; while echo y 2>/dev/null; do :; done; exit 3")
		local line = p:read("l")
		return line, p:close()`, "y nil exit 3")

	start := time.Now()
	expectProcessLua(t, `
		local p = io.popen("sleep 15 >&1 2>/dev/null & echo hi")
		local line = p:read("l")
		return line, p:close()`, "hi true exit 0")
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("close waited %v for a background process", d)
	}
}

func heapMiB() uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc >> 20
}

func TestStreamedOutputIsReleased(t *testing.T) {
	for name, src := range map[string]string{
		"popen": `
			local p = io.popen("head -c 100000000 /dev/zero")
			sleep() report()
			local n = 0
			for s in function() return p:read(65536) end do n = n + #s end
			report()
			local ok = p:close()
			return n, ok`,
		"spawn": `
			local p = exec.spawn("head", "-c", "100000000", "/dev/zero")
			local n = 0
			for s in function() return p:read() end do n = n + #s end
			report()
			return n, p:wait().success`,
	} {
		t.Run(name, func(t *testing.T) {
			v := newProcessVM(t, vm.NewDefaultProcessProvider())
			base := heapMiB()
			v.SetGlobal("sleep", vm.NewNativeFunc(func(*vm.VM) int {
				time.Sleep(300 * time.Millisecond)
				return 0
			}))
			v.SetGlobal("report", vm.NewNativeFunc(func(*vm.VM) int {
				if h := heapMiB(); h > base+16 {
					t.Errorf("heap grew from %d MiB to %d MiB", base, h)
				}
				return 0
			}))
			if got := strings.Join(runProcessLua(t, v, src), " "); got != "100000000 true" {
				t.Errorf("got %q", got)
			}
		})
	}
}

// A spawned process may write any amount before anybody reads it: waiting first
// and reading afterwards returns everything.
func TestSpawnWaitBeforeReading(t *testing.T) {
	expectProcessLua(t, `
		local p = exec.spawn("sh", "-c", "seq 1 100000; seq 1 100000 >&2")
		local code = p:wait().code
		local n, last = 0
		for l in p:readlines() do n = n + 1; last = l end
		return code, n, last, p:stderr()`, "0 100000 100000 1")
}

func TestLineIteratorsKeepHandleAlive(t *testing.T) {
	const cmd = `for i in 1 2 3 4 5 6; do echo $i; sleep 0.02; done`
	v := newProcessVM(t, vm.NewDefaultProcessProvider())
	v.SetGlobal("cmd", vm.NewString(cmd))
	got := strings.Join(runProcessLua(t, v, `
		local function count(...)
			local n = 0
			for l in ... do
				local a, b, c, d, e, f = {}, {}, {}, {}, {}, {}
				collectgarbage() collectgarbage()
				n = n + 1
			end
			return n
		end
		return count(io.popen(cmd):lines()), count(exec.spawn("sh", "-c", cmd):readlines())`), " ")
	if got != "6 6" {
		t.Errorf("got %q", got)
	}
}
