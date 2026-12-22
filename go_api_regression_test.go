package golua_test

import (
	"testing"

	"github.com/iceisfun/golua/compiler"
	"github.com/iceisfun/golua/parser"
	"github.com/iceisfun/golua/stdlib"
	"github.com/iceisfun/golua/vm"
)

// embedRun runs source on v the way an embedding host does and returns the
// chunk's results.
func embedRun(t *testing.T, v *vm.VM, source string) []vm.Value {
	t.Helper()
	block, err := parser.Parse("embed.lua", source)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	proto, err := compiler.Compile("@embed.lua", block)
	if err != nil {
		t.Fatalf("compile error: %v", err)
	}
	results, err := v.Run(proto)
	if err != nil {
		t.Fatalf("run error: %v", err)
	}
	return results
}

// Results handed to the host belong to the host: a later call into the VM, or
// a collection that clears VM-internal buffers, must not change them.
func TestGoAPIResultsSurviveLaterCalls(t *testing.T) {
	v := vm.New()
	stdlib.Open(v)
	embedRun(t, v, `function f(x) return x, x + 1 end`)
	f := v.GetGlobal("f")

	r1, err := v.ProtectedCall(f, []vm.Value{vm.NewInt(1)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.ProtectedCall(f, []vm.Value{vm.NewInt(100)}); err != nil {
		t.Fatal(err)
	}
	if len(r1) != 2 || r1[0].AsInt() != 1 || r1[1].AsInt() != 2 {
		t.Errorf("ProtectedCall results changed by a later call: %v", r1)
	}

	ra := embedRun(t, v, `return "a", "b"`)
	embedRun(t, v, `return "c", "d"`)
	if len(ra) != 2 || ra[0].AsString() != "a" || ra[1].AsString() != "b" {
		t.Errorf("Run results changed by a later Run: %v", ra)
	}

	r1v := embedRun(t, v, `return 7`)
	embedRun(t, v, `return 8`)
	if len(r1v) != 1 || r1v[0].AsInt() != 7 {
		t.Errorf("single Run result changed by a later Run: %v", r1v)
	}

	rt := embedRun(t, v, `return {}`)
	embedRun(t, v, `collectgarbage()`)
	if len(rt) != 1 || !rt[0].IsTable() {
		t.Errorf("Run result wiped by collectgarbage: %v", rt)
	}

	// A callable table reaches the same function through __call.
	callable := embedRun(t, v, `return setmetatable({}, {__call = function(_, x) return x end})`)
	rc, err := v.ProtectedCall(callable[0], []vm.Value{vm.NewInt(5)})
	if err != nil {
		t.Fatal(err)
	}
	embedRun(t, v, `return 9`)
	if len(rc) != 1 || rc[0].AsInt() != 5 {
		t.Errorf("__call results changed by a later Run: %v", rc)
	}
}

// A call without results hands the host nil, not an empty view of the VM's own
// buffer: what a host appends to it must survive the next call.
func TestGoAPINoResultsIsNil(t *testing.T) {
	for _, body := range []string{
		``,
		`return`,
		`return ...`,
		`return table.sort({})`,
		`return (function() end)()`,
		`local c <close> = setmetatable({}, {__close = function() return 1 end}) return`,
	} {
		v := vm.New()
		stdlib.Open(v)
		embedRun(t, v, `function two() return "A", "B" end function f(...) `+body+` end`)
		check := func(how string, res []vm.Value) {
			t.Helper()
			if res != nil {
				t.Errorf("%s of %q: got %#v (cap %d), want nil", how, body, res, cap(res))
			}
			res = append(res, vm.NewString("host"))
			if _, err := v.ProtectedCall(v.GetGlobal("two"), nil); err != nil {
				t.Fatal(err)
			}
			if got := res[0].AsString(); got != "host" {
				t.Errorf("%s of %q: appended value became %q", how, body, got)
			}
		}
		check("Run", embedRun(t, v, body))
		res, err := v.ProtectedCall(v.GetGlobal("f"), nil)
		if err != nil {
			t.Fatal(err)
		}
		check("ProtectedCall", res)
	}
}
