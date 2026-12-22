package stdlib_test

import (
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
