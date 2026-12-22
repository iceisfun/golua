package golua_test

// Coroutines of a long-lived VM: finished and never-started ones must not
// outlive their thread object.

import (
	"runtime"
	"testing"

	"github.com/iceisfun/golua/v2/stdlib"
	"github.com/iceisfun/golua/v2/vm"
)

func reuseVM(t *testing.T) (*vm.VM, func(src string) ([]vm.Value, error)) {
	t.Helper()
	v := vm.New()
	v.SetDebugProvider(vm.NewDefaultDebugProvider())
	stdlib.Open(v)
	return v, func(src string) ([]vm.Value, error) {
		t.Helper()
		return v.Run(compileLua(t, src, "=reuse"))
	}
}

func TestDeadCoroutinesAreNotRetained(t *testing.T) {
	cases := map[string]string{
		"wrap finished":    `coroutine.wrap(function(a) return a end)(1)`,
		"create finished":  `coroutine.resume(coroutine.create(function() return 1 end))`,
		"create errored":   `coroutine.resume(coroutine.create(function() error("x") end))`,
		"wrap errored":     `pcall(coroutine.wrap(function() error("x") end))`,
		"self closed":      `coroutine.resume(coroutine.create(function() coroutine.close() end))`,
		"never started":    `coroutine.create(function() end)`,
		"finished later":   `local f = coroutine.wrap(function() coroutine.yield() end) f() f()`,
		"closed suspended": `local c = coroutine.create(coroutine.yield) coroutine.resume(c) coroutine.close(c)`,
	}
	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			const n = 2000
			v, run := reuseVM(t)
			before := heap()
			if _, err := run("for i = 1, " + itoa(n) + " do " + body + " end"); err != nil {
				t.Fatal(err)
			}
			if per := (heap() - before) / n; per > 1000 {
				t.Errorf("%d bytes retained per coroutine", per)
			}
			runtime.KeepAlive(v)
		})
	}

	// A coroutine whose body creates the next one must not keep its creator.
	t.Run("chain", func(t *testing.T) {
		const n = 2000
		v, run := reuseVM(t)
		before := heap()
		if _, err := run(`
			local body
			body = function() return coroutine.create(body) end
			local co = coroutine.create(body)
			for i = 1, ` + itoa(n) + ` do local ok, nxt = coroutine.resume(co) co = nxt end
			last = co`); err != nil {
			t.Fatal(err)
		}
		if per := (heap() - before) / n; per > 1000 {
			t.Errorf("%d bytes retained per coroutine", per)
		}
		runtime.KeepAlive(v)
	})
}

// A dead coroutine is no longer registered anywhere, but everything that can be
// asked of it through its thread object still has to work.
func TestDeadCoroutineStaysDead(t *testing.T) {
	_, run := reuseVM(t)
	if _, err := run(`
		local function isdead(co)
			assert(coroutine.status(co) == "dead")
			local ok, msg = coroutine.resume(co)
			assert(ok == false and msg == "cannot resume dead coroutine", msg)
			assert(coroutine.status(co) == "dead")
		end

		-- finished
		local co = coroutine.create(function() return 1 end)
		assert(coroutine.resume(co))
		collectgarbage()
		isdead(co)
		assert(debug.traceback(co) == "stack traceback:")
		assert(debug.getinfo(co, 0) == nil)
		assert(coroutine.close(co) == true)
		isdead(co)

		-- errored, with a pending to-be-closed variable
		local closed
		co = coroutine.create(function()
			local x <close> = setmetatable({}, {__close = function(_, e) closed = e end})
			local here = 42
			error("boom", 0)
		end)
		assert(not coroutine.resume(co))
		collectgarbage()
		isdead(co)
		assert(closed == nil)
		local name, val = debug.getlocal(co, 1, 2)
		assert(name == "here" and val == 42)
		assert(debug.traceback(co):find("in global 'error'", 1, true))
		local ok, e = coroutine.close(co)
		assert(ok == false and e == "boom" and closed == "boom")
		assert(coroutine.close(co) == true)
		isdead(co)

		-- closed while suspended, with an error from the handler
		co = coroutine.create(function()
			local x <close> = setmetatable({}, {__close = function() error("late", 0) end})
			coroutine.yield()
		end)
		assert(coroutine.resume(co))
		ok, e = coroutine.close(co)
		assert(ok == false and e == "late")
		assert(coroutine.close(co) == true)
		isdead(co)

		-- never started
		co = coroutine.create(print)
		collectgarbage()
		assert(coroutine.status(co) == "suspended")
		assert(coroutine.close(co) == true)
		isdead(co)

		-- wrap
		local f = coroutine.wrap(function() end)
		f()
		local ok, e = pcall(f)
		assert(not ok and e:find("cannot resume dead coroutine", 1, true))

		-- running and normal
		local outer
		outer = coroutine.create(function()
			assert(coroutine.status(outer) == "running")
			coroutine.wrap(function() assert(coroutine.status(outer) == "normal") end)()
			assert(coroutine.status(outer) == "running")
		end)
		assert(coroutine.resume(outer))
	`); err != nil {
		t.Fatal(err)
	}
}
