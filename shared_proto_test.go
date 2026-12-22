package golua

import (
	"sync"
	"testing"

	"github.com/iceisfun/golua/v2/compiler"
	"github.com/iceisfun/golua/v2/parser"
	"github.com/iceisfun/golua/v2/stdlib"
	"github.com/iceisfun/golua/v2/vm"
)

func compileShared(t *testing.T, src string) *compiler.Proto {
	t.Helper()
	block, err := parser.Parse("shared", src)
	if err != nil {
		t.Fatal(err)
	}
	proto, err := compiler.Compile("shared", block)
	if err != nil {
		t.Fatal(err)
	}
	return proto
}

// One compiled chunk may run on many VMs at once.
func TestSharedProtoAcrossConcurrentVMs(t *testing.T) {
	const src = `
		local function f(x) return x * 3 + 0.5, "k" .. x, nil, true end
		local t = { name = "n" }
		for i = 1, 50 do
			t[i] = function(y) return y + 7, t.name end
		end
		local sum = 0
		for i = 1, 50 do sum = sum + t[i](i) + (f(i)) end
		return sum, select(2, f(1)), (select(2, t[1](1)))`
	proto := compileShared(t, src)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v := vm.New()
			stdlib.Open(v)
			res, err := v.Run(proto)
			if err != nil {
				t.Error(err)
				return
			}
			if len(res) != 3 || res[0].AsFloat() != 5475 || res[1].AsString() != "k1" || res[2].AsString() != "n" {
				t.Errorf("got %v", res)
			}
		}()
	}
	wg.Wait()
}

func runShared(t *testing.T, p *compiler.Proto) string {
	t.Helper()
	res, err := vm.New().Run(p)
	if err != nil {
		t.Fatal(err)
	}
	return res[0].AsString()
}

// Running a compiled function only reads it, so a host may copy it meanwhile.
// The race detector reports a VM that writes to the prototype.
func TestCopyProtoWhileRunning(t *testing.T) {
	for range 200 {
		proto := compileShared(t, `local function f() return "a" end return f()`)
		var wg sync.WaitGroup
		var outer, inner compiler.Proto
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := vm.New().Run(proto); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			outer, inner = *proto, *proto.Protos[0]
		}()
		wg.Wait()
		if got := runShared(t, &outer); got != "a" {
			t.Fatalf("copy returned %q", got)
		}
		if got := runShared(t, &inner); got != "a" {
			t.Fatalf("copy of the nested function returned %q", got)
		}
	}
}

// Between runs a host may give a compiled function, or a copy of it, other
// constants.
func TestChangedProtoConstants(t *testing.T) {
	proto := compileShared(t, `local a = "before" return a`)
	if got := runShared(t, proto); got != "before" {
		t.Fatalf("got %q", got)
	}
	changed := *proto
	changed.Constants = make([]compiler.Value, len(proto.Constants))
	for i := range changed.Constants {
		changed.Constants[i] = compiler.StringValue("after")
	}
	if got := runShared(t, &changed); got != "after" {
		t.Errorf("copy returned %q", got)
	}
	if got := runShared(t, proto); got != "before" {
		t.Errorf("original now returns %q", got)
	}
	for i := range proto.Constants {
		proto.Constants[i] = compiler.StringValue("patched")
	}
	if got := runShared(t, proto); got != "patched" {
		t.Errorf("patched original returned %q", got)
	}
}
