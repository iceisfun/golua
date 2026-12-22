package golua_test

import (
	"testing"

	"github.com/iceisfun/golua/stdlib"
	"github.com/iceisfun/golua/vm"
)

// A native may return more values than a fresh stack holds without calling
// EnsureStack, on the main VM and in a coroutine alike.
func TestNativeSetGrowsStack(t *testing.T) {
	v := vm.New()
	stdlib.Open(v)
	v.SetGlobal("many", vm.NewNativeFunc(func(v *vm.VM) int {
		n := int(v.Get(1).AsInt())
		for i := 0; i < n; i++ {
			v.Set(i, vm.NewInt(int64(i+1)))
		}
		return n
	}))
	embedRun(t, v, `
		local function check(n)
			local r = table.pack(many(n))
			assert(r.n == n)
			for i = 1, n do assert(r[i] == i) end
			assert(select("#", many(n)) == n)
		end
		for _, n in ipairs{1, 60, 64, 65, 200, 1000} do
			check(n)
			coroutine.wrap(check)(n)
		end`)
}

// A coroutine starts with little stack and has to keep its registers, varargs
// and open upvalues intact while it grows to whatever depth it is taken to.
func TestCoroutineStackGrowth(t *testing.T) {
	v := vm.New()
	stdlib.Open(v)
	embedRun(t, v, `
		local function down(n, ...)
			local a, b, c = n, -n, select("#", ...)
			local function bump() a = a + 1 end
			if n > 0 then
				local r = down(n - 1, n, ...)
				bump()
				assert(b == -n and a == n + 1 and c == select("#", ...))
				return r + 1
			end
			bump()
			assert(coroutine.yield(a) == "go")
			return 0
		end
		for _, depth in ipairs{0, 1, 2, 5, 17, 90} do
			local co = coroutine.create(down)
			local ok, x = coroutine.resume(co, depth)
			assert(ok and x == 1, x)
			local ok, x = coroutine.resume(co, "go")
			assert(ok and x == depth, x)
			assert(coroutine.status(co) == "dead")
		end`)
}

// VMs share the function objects of the standard library, but nothing a script
// can change.
func TestLibrariesArePerVM(t *testing.T) {
	a, b := vm.New(), vm.New()
	stdlib.Open(a)
	stdlib.Open(b)
	embedRun(t, a, `
		string.len, math.floor, table.concat, print = nil, nil, nil, nil
		string.extra, bit32.extra = 1, 1
		getmetatable("").__add = nil
		math.randomseed(42)`)
	embedRun(t, b, `
		assert(("abc"):len() == 3 and math.floor(1.5) == 1)
		assert(table.concat{1, 2} == "12" and print)
		assert(string.extra == nil and bit32.extra == nil)
		assert("1" + 1 == 2)`)
}

// A function created in a package-level variable, as those of the standard
// library are, can be held by a weak table. Up to Go 1.24 that needs it to be on
// the heap: weak.Make aborts the process otherwise.
var packageLevelFunc = vm.NewNativeFunc(func(v *vm.VM) int { return 0 })

func TestWeakTableHoldsSharedFunctions(t *testing.T) {
	v := vm.New()
	stdlib.Open(v)
	v.SetGlobal("hostfunc", packageLevelFunc)
	embedRun(t, v, `
		local names, funcs = setmetatable({}, {__mode = "k"}), setmetatable({}, {__mode = "v"})
		local n = 0
		local function add(f, name)
			names[f], funcs[name] = name, f
			assert(names[f] == name and funcs[name] == f, name)
			n = n + 1
		end
		for lib, t in pairs(package.loaded) do
			for name, f in pairs(t) do
				if type(f) == "function" then add(f, lib .. "." .. name) end
			end
		end
		for name, f in pairs(getmetatable("")) do
			if type(f) == "function" then add(f, name) end
		end
		assert(names[hostfunc] == "_G.hostfunc" and n > 100, n)
		collectgarbage()
		for name, f in pairs(funcs) do assert(names[f], name) end`)
}
