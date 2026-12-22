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
