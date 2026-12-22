package golua_test

import (
	"context"
	"strings"
	"testing"

	"github.com/iceisfun/golua/v2/compiler"
	"github.com/iceisfun/golua/v2/parser"
	"github.com/iceisfun/golua/v2/stdlib"
	"github.com/iceisfun/golua/v2/vm"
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
		{"self-close", `
			coroutine.wrap(function()
				local a <close> = ` + exit + `
				count() coroutine.close((coroutine.running()))
			end)()`},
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
// errors unwind. The expected logs are those of Lua 5.5.0.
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
		{"self-close in close", `
			coroutine.wrap(function()
				pcall(function()
					local a <close> = C(function() T 'a' coroutine.close((coroutine.running())) end)
					error 'x'
				end)
				T 'not reached'
			end)()`, "a"},
		{"self-close in message handler", `
			T(coroutine.resume(coroutine.create(function()
				xpcall(error, function() T 'h' coroutine.close((coroutine.running())) end)
				T 'not reached'
			end)))`, "h;true"},
		{"self-close while being closed", `
			local co = coroutine.create(function()
				local a <close> = C(function() T 'a' end)
				local b <close> = C(function() T 'b' coroutine.close((coroutine.running())) end)
				coroutine.yield()
			end)
			coroutine.resume(co)
			T(coroutine.close(co))`, "b;a;true"},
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
