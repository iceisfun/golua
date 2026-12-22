package golua_test

import (
	"testing"

	"github.com/iceisfun/golua/v2/compiler"
	"github.com/iceisfun/golua/v2/parser"
	"github.com/iceisfun/golua/v2/stdlib"
	"github.com/iceisfun/golua/v2/vm"
)

// A native with many arguments borrows its argument buffer from the VM. Nested
// calls, tail calls and a hook installed mid-call must each see their own.
func TestNativeManyArgsNested(t *testing.T) {
	src := `
local args = {}
for i = 1, 40 do args[i] = i end

local function count(...) return select('#', ...) end
local function last(...) return (select(-1, ...)) end
for i = 1, 3 do
  assert(count(table.unpack(args)) == 40)
  assert(last(table.unpack(args)) == 40)
  local ok, a, b = pcall(function(...)
    assert(math.max(...) == 40)
    return select('#', ...), math.min(...)
  end, table.unpack(args))
  assert(ok and a == 40 and b == 1)
end

local seen
local function hook()
  local info = debug.getinfo(2, "f")
  if info.func == pcall and not seen then
    seen = {}
    for i = 1, 20 do seen[i] = select(2, debug.getlocal(2, i)) end
  end
end
local function body()
  math.max(table.unpack(args, 21))
  debug.sethook(hook, "r")
end
pcall(body, table.unpack(args, 1, 19))
debug.sethook()
assert(seen[1] == body)
for i = 2, 20 do assert(seen[i] == i - 1, i) end

seen = nil
;(function() return pcall(body, table.unpack(args, 1, 19)) end)()
debug.sethook()
assert(seen[1] == body and seen[20] == 19)
`
	block, err := parser.Parse("many_args", src)
	if err != nil {
		t.Fatal(err)
	}
	proto, err := compiler.Compile("many_args", block)
	if err != nil {
		t.Fatal(err)
	}
	v := vm.New()
	if err := v.SetDebugProvider(vm.NewDefaultDebugProvider()); err != nil {
		t.Fatal(err)
	}
	stdlib.Open(v)
	if _, err := v.Run(proto); err != nil {
		t.Fatal(err)
	}
}

// Calling a native with many arguments must not allocate per call.
func TestNativeManyArgsAllocs(t *testing.T) {
	block, err := parser.Parse("allocs", `
local function f(...) for i = 1, 1000 do local n = select('#', ...) end end
f(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16)`)
	if err != nil {
		t.Fatal(err)
	}
	proto, err := compiler.Compile("allocs", block)
	if err != nil {
		t.Fatal(err)
	}
	v := vm.New()
	stdlib.Open(v)
	allocs := testing.AllocsPerRun(10, func() {
		if _, err := v.Run(proto); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 100 {
		t.Errorf("%v allocations for 1000 calls", allocs)
	}
}
