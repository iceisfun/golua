package golua_test

// Coroutines of a long-lived VM: finished and never-started ones must not
// outlive their thread object, and existing ones must run under the context and
// limits of whoever resumes them, not those in force when they were created.

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func TestCoroutineSurvivesCancelledRequestContext(t *testing.T) {
	v, run := reuseVM(t)
	ctx, cancel := context.WithCancel(context.Background())
	v.SetContext(ctx)
	if _, err := run(`
		gen = coroutine.wrap(function() local n = 0 while true do n = n + 1 coroutine.yield(n) end end)
		gen()
		fresh = coroutine.wrap(function() for i = 1, 100 do end return "ran" end)
		closed = 0
		local function closer()
			local x <close> = setmetatable({}, {__close = function()
				for i = 1, 100 do closed = closed + 1 end
			end})
			coroutine.yield()
		end
		pending = coroutine.create(closer)
		coroutine.resume(pending)
	`); err != nil {
		t.Fatal(err)
	}
	cancel()

	v.SetContext(context.Background())
	res, err := run(`return gen(), fresh(), coroutine.close(pending), closed`)
	if err != nil {
		t.Fatalf("coroutine from an earlier request was killed by its context: %v", err)
	}
	for i, want := range []string{"2", "ran", "true", "100"} {
		if res[i].String() != want {
			t.Errorf("result %d = %s, want %s", i+1, res[i], want)
		}
	}
}

func TestNewDeadlineStopsOldCoroutine(t *testing.T) {
	v, run := reuseVM(t)
	if _, err := run(`
		shared = {}
		co = coroutine.create(function()
			-- The nested one is older than the deadline as well.
			local inner = coroutine.wrap(function()
				coroutine.yield()
				local i = 0
				while true do i = i + 1 shared[i % 100] = i end
			end)
			inner()
			coroutine.yield()
			inner()
		end)
		coroutine.resume(co)
	`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	v.SetContext(ctx)
	start := time.Now()
	res, _ := run(`return coroutine.resume(co)`)
	if len(res) > 0 && res[0].AsBool() {
		t.Fatal("endless coroutine returned")
	}
	if d := time.Since(start); d > 900*time.Millisecond {
		t.Errorf("resume returned after %v: the coroutine did not see the deadline", d)
	}

	v.SetContext(context.Background())
	// Collides with the coroutine's goroutine if that is still running.
	if _, err := run(`
		for i = 1, 3e5 do shared[i % 100] = i end
		assert(coroutine.status(co) == "dead")
	`); err != nil {
		t.Fatal(err)
	}
}

func TestSetLimitsReachesExistingCoroutine(t *testing.T) {
	v, run := reuseVM(t)
	if _, err := run(`
		co = coroutine.wrap(function() coroutine.yield() for i = 1, 1e7 do end end)
		co()
		deep = coroutine.wrap(function()
			coroutine.yield()
			local function f(n) return n == 0 and 0 or 1 + f(n - 1) end
			return pcall(f, 1000)
		end)
		deep()
	`); err != nil {
		t.Fatal(err)
	}
	v.SetLimits(vm.Limits{MaxInstructions: 1000})
	if _, err := run(`co()`); err == nil || !strings.Contains(err.Error(), "instruction limit exceeded") {
		t.Errorf("err = %v, want the instruction limit", err)
	}

	v.SetLimits(vm.Limits{MaxCallDepth: 100})
	res, err := run(`return deep()`)
	if err != nil {
		t.Fatal(err)
	}
	if res[0].AsBool() || !strings.Contains(res[1].String(), "stack overflow") {
		t.Errorf("deep() = %v, want a stack overflow", res)
	}
}

// The extra call depth a message handler gets is its own: a coroutine it
// resumes keeps the configured limit.
func TestCoroutineResumedInMessageHandlerKeepsDepthLimit(t *testing.T) {
	_, run := reuseVM(t)
	if _, err := run(`
		local function f(n) return n == 0 and 0 or 1 + f(n - 1) end
		local co = coroutine.wrap(function() while true do coroutine.yield(f(3000)) end end)
		assert(co() == 3000)
		local ok, r = xpcall(error, function() return co() end, "x")
		assert(ok == false and r == 3000, r)
		local ok, r = xpcall(error, function()
			return coroutine.wrap(function() return f(3000) end)()
		end, "x")
		assert(ok == false and r == 3000, r)
	`); err != nil {
		t.Fatal(err)
	}
}

// A coroutine stuck in a native call that ignores the deadline is given up for
// dead, and unwinds without running more of its body once the call returns.
func TestCoroutineBlockedPastGraceIsDead(t *testing.T) {
	v, run := reuseVM(t)
	release := make(chan struct{})
	returned := make(chan struct{})
	var after atomic.Int64
	v.SetGlobal("block", vm.NewNativeFunc(func(*vm.VM) int {
		<-release
		close(returned)
		return 0
	}))
	v.SetGlobal("after", vm.NewNativeFunc(func(*vm.VM) int { after.Add(1); return 0 }))
	if _, err := run(`
		co = coroutine.create(function()
			coroutine.yield()
			block()
			coroutine.yield()
			after()
		end)
		coroutine.resume(co)
	`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	v.SetContext(ctx)
	_, _ = run(`coroutine.resume(co)`)

	v.SetContext(context.Background())
	check := `
		assert(coroutine.status(co) == "dead", coroutine.status(co))
		assert(select(2, coroutine.resume(co)) == "cannot resume dead coroutine")
	`
	if _, err := run(check + `coroutine.close(co)`); err != nil {
		t.Fatal(err)
	}
	base := runtime.NumGoroutine()
	close(release)
	<-returned
	for i := 0; runtime.NumGoroutine() >= base && i < 100; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n >= base {
		t.Errorf("the coroutine's goroutine did not exit (%d goroutines, was %d)", n, base)
	}
	if after.Load() != 0 {
		t.Error("the coroutine went on running after it was given up")
	}
	if _, err := run(check + `coroutine.close(co)`); err != nil {
		t.Fatal(err)
	}
}

// VM.Close runs the <close> handlers of suspended coroutines even if the
// context of the last request has been cancelled.
func TestVMCloseRunsHandlersAfterCancelledRequest(t *testing.T) {
	v, run := reuseVM(t)
	ctx, cancel := context.WithCancel(context.Background())
	v.SetContext(ctx)
	if _, err := run(`
		closed = 0
		coroutine.wrap(function()
			local x <close> = setmetatable({}, {__close = function()
				for i = 1, 100 do closed = closed + 1 end
			end})
			coroutine.yield()
		end)()
		idle = coroutine.create(print)
	`); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := v.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := v.GetGlobal("closed").String(); got != "100" {
		t.Errorf("closed = %s, want 100", got)
	}
	v.SetContext(context.Background())
	if _, err := run(`assert(coroutine.status(idle) == "dead")`); err != nil {
		t.Error(err)
	}
}

// A message handler running at or above the depth limit, as after a stack
// overflow, can still use coroutines, new or old.
func TestCoroutineInStackOverflowHandler(t *testing.T) {
	for _, depth := range []int{0, 200} {
		t.Run("MaxCallDepth="+itoa(depth), func(t *testing.T) {
			v, run := reuseVM(t)
			v.SetLimits(vm.Limits{MaxCallDepth: depth})
			if _, err := run(`
				local function inf(n) return 1 + inf(n + 1) end
				local function check(want, handler)
					local ok, got = xpcall(inf, handler, 1)
					assert(ok == false and got == want, got)
				end
				check("handled", function() return coroutine.wrap(function() return "handled" end)() end)
				check("123", function()
					local t = {}
					for w in coroutine.wrap(function()
						for i = 1, 3 do coroutine.yield(tostring(i)) end
					end) do t[#t + 1] = w end
					return table.concat(t)
				end)
				check("nested", function()
					return coroutine.wrap(function()
						return coroutine.wrap(function() return "nested" end)()
					end)()
				end)
				check("closed", function()
					local r
					local co = coroutine.create(function()
						local x <close> = setmetatable({}, {__close = function() r = string.lower("CLOSED") end})
						coroutine.yield()
					end)
					coroutine.resume(co)
					assert(coroutine.close(co))
					return r
				end)

				-- One that outlives the handler goes back to the normal limit,
				-- counted from where it is resumed.
				local kept
				check(1, function()
					kept = coroutine.wrap(function()
						coroutine.yield(1)
						local depth = 0
						local function f() depth = depth + 1 return 1 + f() end
						local ok, e = pcall(f)
						return ok, e, depth
					end)
					return kept()
				end)
				local ok, e, depth = kept()
				assert(ok == false and e:find("stack overflow", 1, true), e)
				local limit = ` + itoa(map[int]int{0: vm.DefaultMaxCallDepth, 200: 200}[depth]) + `
				assert(depth > limit - 20 and depth <= limit, depth)
			`); err != nil {
				t.Fatal(err)
			}
		})
	}

	// An ordinary error raised just below the limit.
	_, run := reuseVM(t)
	if _, err := run(`
		local function deep(n) if n == 0 then error("x", 0) end return 1 + deep(n - 1) end
		for _, d in ipairs{9000, 9900, 9980, 9990} do
			local ok, r = xpcall(deep, function(e)
				return coroutine.wrap(function()
					local function g(n) if n == 0 then return e .. d end local r = g(n - 1) return r end
					return g(20)
				end)()
			end, d)
			assert(ok == false and r == "x" .. d, r)
		end
	`); err != nil {
		t.Fatal(err)
	}
}

// A <close> handler blocked in a native call that honours its context is woken
// when its grace ends, so VM.Close leaks no goroutine, reaches every coroutine,
// and does not wait a full grace for each one of a cancelled request.
func TestVMCloseWakesBlockedCloseHandlers(t *testing.T) {
	const op = `ch:send("bye")`
	for _, tc := range []struct {
		name   string
		op     string
		cancel bool
		n      int
	}{
		{"cancelled send", op, true, 10},
		{"cancelled recv", `ch:recv()`, true, 10},
		{"live send", op, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, run := reuseVM(t)
			v.SetChanProvider(vm.NewDefaultChanProvider())
			stdlib.Open(v)
			base := runtime.NumGoroutine()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			v.SetContext(ctx)
			if _, err := run(`
				entered = 0
				local ch = chan.make(0)
				for i = 1, ` + itoa(tc.n) + ` do
					coroutine.wrap(function()
						local x <close> = setmetatable({}, {__close = function()
							entered = entered + 1
							` + tc.op + `
						end})
						coroutine.yield()
					end)()
				end`); err != nil {
				t.Fatal(err)
			}
			if tc.cancel {
				cancel()
			}
			start := time.Now()
			v.Close(context.Background())
			if d := time.Since(start); d > 4*time.Second {
				t.Errorf("Close took %v", d)
			}
			for i := 0; runtime.NumGoroutine() > base && i < 100; i++ {
				time.Sleep(10 * time.Millisecond)
			}
			if n := runtime.NumGoroutine() - base; n > 0 {
				t.Errorf("%d goroutines leaked", n)
			}
			if got := v.GetGlobal("entered").String(); got != itoa(tc.n) {
				t.Errorf("%s handlers ran, want %d", got, tc.n)
			}
		})
	}
}

// The <close> handlers of a coroutine left over from an earlier request are
// charged to the instruction budget as it stands when they run, not to the
// count at which the coroutine stopped.
func TestCloseHandlersUseCurrentInstructionBudget(t *testing.T) {
	const create = `
		n = 0
		for i = 1, 450000 do end
		co = coroutine.%s(function()
			local x <close> = setmetatable({}, {__close = function()
				for i = 1, 100 do n = n + 1 end
			end})
			for i = 1, 450000 do end
			%s
		end)
		%s`
	for _, tc := range []struct {
		name, fn, last, start string
		close                 string // empty: VM.Close
		want                  string
	}{
		{"close suspended", "create", "coroutine.yield()", "coroutine.resume(co)",
			`return coroutine.close(co)`, "true"},
		{"close dead", "create", "error('boom', 0)", "coroutine.resume(co)",
			`return select(2, coroutine.close(co))`, "boom"},
		{"wrap error", "wrap", "coroutine.yield() error('boom', 0)", "co()",
			`return (select(2, pcall(co)):match("boom$"))`, "boom"},
		{"VM.Close", "create", "coroutine.yield()", "coroutine.resume(co)", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, run := reuseVM(t)
			v.SetLimits(vm.Limits{MaxInstructions: 1000000})
			if _, err := run(fmt.Sprintf(create, tc.fn, tc.last, tc.start)); err != nil {
				t.Fatal(err)
			}
			v.ResetInstructionCount()
			v.SetLimits(vm.Limits{MaxInstructions: 100000})
			if tc.close == "" {
				v.Close(context.Background())
			} else if res, err := run(tc.close); err != nil {
				t.Fatal(err)
			} else if len(res) != 1 || res[0].String() != tc.want {
				t.Errorf("got %v, want %s", res, tc.want)
			}
			if got := v.GetGlobal("n").String(); got != "100" {
				t.Errorf("handler stopped after %s of 100 iterations", got)
			}
		})
	}

	// The handlers still count against the closer's budget.
	t.Run("bounded", func(t *testing.T) {
		v, run := reuseVM(t)
		v.SetLimits(vm.Limits{MaxInstructions: 10000})
		if _, err := run(`
			for i = 1, 1000 do
				local co = coroutine.create(function()
					local x <close> = setmetatable({}, {__close = function() for i = 1, 100 do end end})
					coroutine.yield()
				end)
				coroutine.resume(co)
				coroutine.close(co)
			end`); err == nil || !strings.Contains(err.Error(), "instruction limit exceeded") {
			t.Errorf("err = %v, want the instruction limit", err)
		}
	})
}

// VM.Close lets <close> handlers finish whatever stopped the last script, but
// still bounds each of them by the instruction limit.
func TestVMCloseRunsHandlersOfStoppedVM(t *testing.T) {
	const create = `
		n = 0
		for i = 1, 3 do
			coroutine.wrap(function()
				local x <close> = setmetatable({}, {__close = function()
					for i = 1, %s do n = n + 1 end
				end})
				coroutine.yield()
			end)()
		end`

	t.Run("terminated", func(t *testing.T) {
		v, run := reuseVM(t)
		if _, err := run(fmt.Sprintf(create, "100")); err != nil {
			t.Fatal(err)
		}
		v.Terminate()
		v.Close(context.Background())
		if got := v.GetGlobal("n").String(); got != "300" {
			t.Errorf("n = %s, want 300", got)
		}
	})

	t.Run("budget used up", func(t *testing.T) {
		v, run := reuseVM(t)
		v.SetLimits(vm.Limits{MaxInstructions: 10000})
		if _, err := run(fmt.Sprintf(create, "100") + ` while true do end`); err == nil {
			t.Fatal("the instruction limit did not stop the script")
		}
		v.Close(context.Background())
		if got := v.GetGlobal("n").String(); got != "300" {
			t.Errorf("n = %s, want 300", got)
		}
	})

	t.Run("runaway handler", func(t *testing.T) {
		v, run := reuseVM(t)
		v.SetLimits(vm.Limits{MaxInstructions: 10000})
		if _, err := run(fmt.Sprintf(create, "math.huge")); err != nil {
			t.Fatal(err)
		}
		v.Close(context.Background())
		if n, _ := v.GetGlobal("n").ToInt(); n < 3*9000 || n > 3*11000 {
			t.Errorf("n = %d, want about 10000 per handler", n)
		}
	})

	t.Run("unlimited budget", func(t *testing.T) {
		v, run := reuseVM(t)
		v.SetLimits(vm.Limits{MaxInstructions: math.MaxInt64})
		if _, err := run(fmt.Sprintf(create, "100")); err != nil {
			t.Fatal(err)
		}
		v.Close(context.Background())
		if got := v.GetGlobal("n").String(); got != "300" {
			t.Errorf("n = %s, want 300", got)
		}
	})
}
