package golua_test

import (
	"context"
	"strings"
	"testing"

	"github.com/iceisfun/golua/compiler"
	"github.com/iceisfun/golua/parser"
	"github.com/iceisfun/golua/stdlib"
	"github.com/iceisfun/golua/vm"
)

const closeUnwindPrelude = `
local log = {}
local function T(...)
  local t = table.pack(...)
  for i = 1, t.n do t[i] = tostring(t[i]) end
  log[#log + 1] = table.concat(t, ' ')
end
local function C(f) return setmetatable({}, {__close = f}) end
`

// runCloseUnwind runs source and returns its value, or the code it passed to
// os.exit when exited is true.
func runCloseUnwind(t *testing.T, v *vm.VM, source string) (result string, code int, exited bool) {
	t.Helper()
	block, err := parser.Parse("t.lua", closeUnwindPrelude+source)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	proto, err := compiler.Compile("t.lua", block)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	defer func() {
		if r := recover(); r != nil {
			exit, ok := r.(*vm.LuaExitError)
			if !ok {
				t.Fatalf("Run panicked with %#v", r)
			}
			code, exited = exit.Code, true
		}
	}()
	results, err := v.Run(proto)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(results) > 0 {
		result = results[0].String()
	}
	return result, 0, false
}

func newCloseUnwindVM(t *testing.T) *vm.VM {
	t.Helper()
	v := vm.New()
	if err := v.SetOsProvider(vm.NewDefaultOsProvider()); err != nil {
		t.Fatal(err)
	}
	if err := v.SetDebugProvider(vm.NewDefaultDebugProvider()); err != nil {
		t.Fatal(err)
	}
	if err := v.SetExitHandler(vm.NewDefaultExitHandler()); err != nil {
		t.Fatal(err)
	}
	stdlib.Open(v)
	t.Cleanup(func() { v.Close(context.Background()) })
	return v
}

// TestExitDuringErrorHandling covers os.exit called while an error is being
// handled or a coroutine is being closed: it ends the script, once.
func TestExitDuringErrorHandling(t *testing.T) {
	const exit = `C(function() os.exit(7) end)`
	tests := []struct{ name, source string }{
		{"message handler", `xpcall(function() error 'x' end, function() count() os.exit(7) end)`},
		{"message handler for a close error", `
			xpcall(function() local a <close> = C(function() error 'y' end) error 'x' end,
				function(m) if m:find 'y' then count() os.exit(7) end return m end)`},
		{"close under pcall", `pcall(function() local a <close> = ` + exit + ` count() error 'x' end)`},
		{"nested close", `
			pcall(function()
				local a <close> = C(function() local b <close> = ` + exit + ` count() error 'y' end)
				error 'x'
			end)`},
		{"close with nothing protecting", `local a <close> = ` + exit + ` count() error 'x'`},
		{"coroutine.close suspended", `
			local co = coroutine.create(function() local a <close> = ` + exit + ` coroutine.yield() end)
			coroutine.resume(co) count() coroutine.close(co)`},
		{"coroutine.close errored", `
			local co = coroutine.create(function() local a <close> = ` + exit + ` error 'x' end)
			coroutine.resume(co) count() pcall(coroutine.close, co)`},
		{"coroutine.wrap error", `
			pcall(coroutine.wrap(function() local a <close> = ` + exit + ` count() error 'x' end))`},
		{"message handler in a coroutine", `
			coroutine.wrap(function() xpcall(error, function() count() os.exit(7) end) end)()`},
		{"os.exit closing an erroring variable", `
			pcall(function() local a <close> = C(function() count() error 'y' end) os.exit(7, true) end)`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := newCloseUnwindVM(t)
			calls := 0
			v.SetGlobal("count", vm.NewNativeFunc(func(*vm.VM) int { calls++; return 0 }))
			_, code, exited := runCloseUnwind(t, v, tt.source)
			if !exited || code != 7 {
				t.Errorf("exited = %v with code %d, want exit code 7", exited, code)
			}
			if calls != 1 {
				t.Errorf("reached the exit %d times, want 1", calls)
			}
			// The host may go on using the VM.
			if got, _, exited := runCloseUnwind(t, v, `return select(2, xpcall(error, function(m) return 'h' .. m end, 'e'))`); exited || got != "he" {
				t.Errorf("after the exit, got %q (exited %v), want \"he\"", got, exited)
			}
		})
	}
}

// TestCloseUnwindOrder checks what __close and message handlers see while
// errors unwind. The expected logs are those of Lua 5.4.8.
func TestCloseUnwindOrder(t *testing.T) {
	const suspendedInClose = `
		local co = coroutine.create(function()
			local outer <close> = C(function(_, e) T('outer', e) %OUTER% end)
			%PCALL%(function()
				local file <close> = C(function(_, e) T('file', e) end)
				local conn <close> = C(function(_, e) T('conn', e) coroutine.yield() end)
				error('x', 0)
			end, function(m) T('handler', m) return m end)
			T 'not reached'
		end)
		coroutine.resume(co)
		T(coroutine.close(co))
		T(coroutine.status(co))`
	suspended := func(pcall, outer string) string {
		return strings.NewReplacer("%PCALL%", pcall, "%OUTER%", outer).Replace(suspendedInClose)
	}
	const outerFails = `pcall(error, 'inner') error('outer failed', 0)`

	tests := []struct{ name, source, want string }{
		{"close coroutine suspended in close, pcall", suspended("pcall", ""),
			"conn x;file nil;outer nil;true;dead"},
		{"close coroutine suspended in close, pcall, close error", suspended("pcall", outerFails),
			"conn x;file nil;outer nil;false outer failed;dead"},
		{"close coroutine suspended in close, xpcall, close error", suspended("xpcall", outerFails),
			"handler x;conn x;file nil;outer nil;false outer failed;dead"},
		{"nested xpcall keeps the outer handler", `
			local function f()
				local a <close> = C(function(_, e) T('a', e) xpcall(error, tostring) error('f', 0) end)
				local b <close> = C(function(_, e) T('b', e) xpcall(type, tostring, 1) error('e', 0) end)
				xpcall(function() end, tostring)
				error('boom', 0)
			end
			T(xpcall(f, function(m) return 'H:' .. m .. ' ' .. tostring(debug.getinfo(3, 'f').func == f) end))`,
			"b H:boom true;a H:e false;false H:f false"},
		{"handler runs for a re-raised value", `
			local function reraise(_, e) T('c', e) error(e, 0) end
			T(xpcall(function()
				local a <close> = C(reraise)
				local b <close> = C(function() error('x', 0) end)
				error('x', 0)
			end, function(m) T('H', m) return m end))`,
			"H x;H x;c x;H x;false x"},
		{"handler stays armed across a library callback", `
			T(xpcall(function()
				local a <close> = C(function(_, e) T('a', e) error('y', 0) end)
				string.gsub('s', 's', function() error('x', 0) end)
			end, function(m) T('H', m) return '<' .. m .. '>' end))`,
			"H x;a <x>;H y;false <y>"},
		{"variables captured in a failed close handler", `
			local get
			pcall(function()
				local a <close> = C(function() local p, q, r, s = 1, 2, 3, 4 T(get(), p, q, r, s) end)
				local b <close> = C(function()
					local p, q, n = 5, 6, 42
					get = function() return n end
					error 'x'
				end)
			end)`, "42 1 2 3 4"},
		{"variables left behind by a failed close handler", `
			pcall(function()
				local a <close> = C(function()
					local x <close> = C(function(_, e) T('x', e) end)
					local y <close> = C(function(_, e) T('y', e) end)
					local z <close> = C(function(_, e) local p, q, r, s, t = 1, 2, 3, 4, 5 T('z', e) error('z', 0) end)
					error('a', 0)
				end)
			end)`, "z a;y z;x z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, exited := runCloseUnwind(t, newCloseUnwindVM(t), tt.source+"\nreturn table.concat(log, ';')")
			if exited || got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

// TestHostProtectedCallInsideXpcall: a host native that calls ProtectedCall and
// handles the error itself is a lua_pcall with no message handler. An xpcall
// around it must neither run its handler on that error nor lose its own error
// to it.
func TestHostProtectedCallInsideXpcall(t *testing.T) {
	v := newCloseUnwindVM(t)
	v.SetGlobal("try", vm.NewNativeFunc(func(v *vm.VM) int {
		result := "ok"
		if _, err := v.ProtectedCall(v.Get(1), nil); err != nil {
			result = "caught " + err.Error()
		}
		v.Set(0, vm.NewString(result))
		return 1
	}))
	got, _, _ := runCloseUnwind(t, v, `
		local function inner() string.gsub('s', 's', function() error('inner', 0) end) end
		local function h(m) T('H', m) return '<' .. m .. '>' end
		T(xpcall(function() return try(inner) end, h))
		T(xpcall(function() error('outer: ' .. try(inner), 0) end, h))
		return table.concat(log, ';')`)
	if want := "true caught inner;H outer: caught inner;false <outer: caught inner>"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// closeChainLimit is a call-depth limit, which is also the bound on nested
// __close passes, that a few hundred coroutines can reach.
const closeChainLimit = 250

func newCloseChainVM(t *testing.T) *vm.VM {
	t.Helper()
	v := newCloseUnwindVM(t)
	v.SetLimits(vm.Limits{MaxCallDepth: closeChainLimit})
	return v
}

// TestCloseChainCountsActiveRecursion checks that the bound on nested __close
// passes counts the passes being executed, and not those of coroutines that are
// suspended inside a handler. The expected results are those of Lua 5.4.8.
func TestCloseChainCountsActiveRecursion(t *testing.T) {
	// suspend(n) leaves n coroutines suspended in a handler of an error unwind.
	const suspend = `
		local alive = {}
		local function suspend(n)
			for i = 1, n do
				local co = coroutine.create(function()
					pcall(function()
						local a <close> = C(function() coroutine.yield() end)
						error 'x'
					end)
					return 'finished'
				end)
				assert(coroutine.resume(co))
				alive[#alive + 1] = co
			end
		end
		local function unwind()
			local closed = false
			local _, e = pcall(function()
				local a <close> = C(function() closed = true end)
				error('x', 0)
			end)
			T(closed, e)
		end
		suspend(300)`
	tests := []struct{ name, source, want string }{
		{"later unwind", suspend + ` unwind()`, "true x"},
		{"later unwind in a coroutine", suspend + ` coroutine.wrap(unwind)()`, "true x"},
		{"later coroutine.close", suspend + `
			local co = coroutine.create(function()
				local a <close> = C(function() T 'closed' end)
				coroutine.yield()
			end)
			coroutine.resume(co)
			T(coroutine.close(co))`, "closed;true"},
		{"later coroutine.wrap error", suspend + `
			T(pcall(coroutine.wrap(function()
				local a <close> = C(function() T 'closed' end)
				error({}, 0)
			end)) == false)`, "closed;true"},
		{"suspended ones resume and close", suspend + `
			local n = 0
			for i, co in ipairs(alive) do
				if i % 2 == 0 then
					if select(2, coroutine.resume(co)) == 'finished' then n = n + 1 end
				elseif coroutine.close(co) then
					n = n + 1
				end
			end
			T(n)
			unwind()`, "300;true x"},
		{"created deep, resumed shallow", `
			local cos = {}
			local function nest(n)
				cos[#cos + 1] = coroutine.create(function()
					local closed = 0
					local function inner(k)
						if k == 0 then return end
						pcall(function()
							local a <close> = C(function() closed = closed + 1 inner(k - 1) end)
							error 'x'
						end)
					end
					inner(40)
					return closed
				end)
				if n == 0 then return end
				pcall(function()
					local a <close> = C(function() nest(n - 1) end)
					error 'x'
				end)
			end
			nest(40)
			T(select(2, coroutine.resume(cos[#cos])))`, "40"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, exited := runCloseUnwind(t, newCloseChainVM(t), tt.source+"\nreturn table.concat(log, ';')")
			if exited || got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

// TestCloseChainBoundsRecursion checks that __close handlers which recurse by
// erroring stop with a "C stack overflow" at the call-depth limit, also when every
// level runs in a coroutine of its own, and that the VM then works normally.
func TestCloseChainBoundsRecursion(t *testing.T) {
	const report = `
		T(depth > 20 and depth <= 250, overflow)
		local closed = false
		pcall(function() local a <close> = C(function() closed = true end) error 'x' end)
		T(closed)`
	const prelude = `
		local depth, overflow = 0, false
		local function note(e) if tostring(e):find('C stack overflow', 1, true) then overflow = true end end
		local recurse
		local function level()
			local _, e = pcall(function()
				local a <close> = C(function() depth = depth + 1 recurse() end)
				error('x', 0)
			end)
			note(e)
		end
		`
	tests := []struct{ name, source string }{
		{"same coroutine", `recurse = level level()`},
		{"through coroutine.resume", `
			recurse = function() local _, e = coroutine.resume(coroutine.create(level)) note(e) end
			level()`},
		{"through coroutine.wrap", `
			recurse = function() coroutine.wrap(level)() end
			level()`},
		{"through coroutines created beforehand", `
			local cos = {}
			for i = 1, 400 do cos[i] = coroutine.create(level) end
			local next = 0
			recurse = function() next = next + 1 coroutine.resume(cos[next]) end
			level()`},
		{"through coroutines resumed in the handler", `
			local cos = {}
			for i = 1, 400 do
				cos[i] = coroutine.create(function()
					pcall(function()
						local a <close> = C(function() coroutine.yield() depth = depth + 1 recurse() end)
						error('x', 0)
					end)
					local _, e = pcall(level)
					note(e)
				end)
				coroutine.resume(cos[i])
			end
			local next = 0
			recurse = function() next = next + 1 if cos[next] then coroutine.resume(cos[next]) end end
			recurse()
			depth = math.min(depth, 250)`},
		{"through errors that escape coroutine.wrap", `
			local function f()
				local a <close> = C(function() depth = depth + 1 coroutine.wrap(f)() end)
				error('x', 0)
			end
			local _, e = pcall(coroutine.wrap(f))
			note(e)`},
		{"through coroutine.close", `
			local function f()
				local a <close> = C(function()
					depth = depth + 1
					local co = coroutine.create(f)
					coroutine.resume(co)
					local _, e = coroutine.close(co)
					note(e)
				end)
				coroutine.yield()
			end
			local co = coroutine.create(f)
			coroutine.resume(co)
			coroutine.close(co)`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, exited := runCloseUnwind(t, newCloseChainVM(t), prelude+tt.source+report+"\nreturn table.concat(log, ';')")
			if want := "true true;true"; exited || got != want {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}
}
