package golua_test

import (
	"testing"

	"github.com/iceisfun/golua/v2/vm"
)

// A native tail call with a variable argument list must not need stack room for
// a second copy of those arguments.
func TestNativeTailCallLargeVarArgs(t *testing.T) {
	runLuaSource(t, `
		local t = {} for i = 1, 600000 do t[i] = 1 end
		local function sel() return select('#', table.unpack(t)) end
		assert(sel() == 600000)
		local function sel1() return select('#', 1, table.unpack(t)) end
		assert(sel1() == 600001)
		local function max() return math.max(table.unpack(t)) end
		assert(max() == 1)
	`, "native_tailcall_args")
}

// The tail-called native reuses the caller's call registers, so the caller's
// locals below them stay as they were.
func TestNativeTailCallKeepsCallerLocals(t *testing.T) {
	runLuaWithDebug(t, `
		local function inspect(x, y)
			local names = {}
			for i = 1, 10 do
				local n, v = debug.getlocal(3, i)
				if not n then break end
				if n:sub(1, 1) ~= "(" then names[#names + 1] = n .. "=" .. tostring(v) end
			end
			return table.concat(names, " ")
		end
		local function caller(p)
			local a, b = p + 1, p + 2
			return pcall(inspect, a, b)
		end
		local ok, s = caller(1)
		assert(ok and s == "p=1 a=2 b=3", s)
	`, "native_tailcall_locals", vm.NewDefaultDebugProvider())
}
