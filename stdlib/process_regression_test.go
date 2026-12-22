package stdlib_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/iceisfun/golua/v2/compiler"
	"github.com/iceisfun/golua/v2/parser"
	"github.com/iceisfun/golua/v2/stdlib"
	"github.com/iceisfun/golua/v2/vm"
)

func newProcessVM(t *testing.T, provider vm.LuaProcessProvider) *vm.VM {
	t.Helper()
	v := vm.New()
	v.SetIoProvider(vm.NewFullIoProvider(t.TempDir()))
	v.SetOsProvider(vm.NewDefaultOsProvider())
	v.SetExecProvider(vm.NewDefaultExecProvider())
	v.SetProcessProvider(provider)
	stdlib.Open(v)
	return v
}

// runProcessLua runs src and returns its results converted with tostring. It
// fails the test when the script takes longer than a hang would.
func runProcessLua(t *testing.T, v *vm.VM, src string) []string {
	t.Helper()
	block, err := parser.Parse("test", src)
	if err != nil {
		t.Fatal(err)
	}
	proto, err := compiler.Compile("test", block)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		vals []vm.Value
		err  error
	}
	ch := make(chan outcome, 1)
	go func() {
		vals, err := v.Run(proto)
		ch <- outcome{vals, err}
	}()
	select {
	case o := <-ch:
		if o.err != nil {
			t.Fatal(o.err)
		}
		out := make([]string, len(o.vals))
		for i, val := range o.vals {
			out[i] = vm.ValueToString(val)
		}
		return out
	case <-time.After(20 * time.Second):
		t.Fatal("script did not return")
		return nil
	}
}

func expectProcessLua(t *testing.T, src, want string) {
	t.Helper()
	v := newProcessVM(t, vm.NewDefaultProcessProvider())
	if got := strings.Join(runProcessLua(t, v, src), " "); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSpawnTimeoutLetsProcessFinish(t *testing.T) {
	expectProcessLua(t, `
		local p = exec.spawn("sh", "-c", "sleep 0.2; echo hello", {timeout = 10000})
		local line = p:readline()
		local r = p:wait()
		return line, r.success, r.code`, "hello true 0")
	expectProcessLua(t, `
		local p = exec.spawn("sh", "-c", "sleep 0.1; echo hello", {timeout = math.maxinteger})
		return p:readline(), p:wait().code`, "hello 0")
}

func TestSpawnTimeoutKillsProcess(t *testing.T) {
	start := time.Now()
	expectProcessLua(t, `
		local r = exec.spawn("sh", "-c", "sleep 15; echo late", {timeout = 200}):wait()
		return r.success, r.signal`, "false 9")
	if d := time.Since(start); d < 200*time.Millisecond || d > 10*time.Second {
		t.Errorf("killed after %v", d)
	}
}

// Closing a popen handle closes the pipe before waiting, so it neither waits
// for a command that writes forever nor for processes the command left behind.
func TestPopenCloseClosesPipeFirst(t *testing.T) {
	expectProcessLua(t, `
		local p = io.popen("trap '' PIPE; while echo y 2>/dev/null; do :; done; exit 3")
		local line = p:read("l")
		return line, p:close()`, "y nil exit 3")

	start := time.Now()
	expectProcessLua(t, `
		local p = io.popen("sleep 15 >&1 2>/dev/null & echo hi")
		local line = p:read("l")
		return line, p:close()`, "hi true exit 0")
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("close waited %v for a background process", d)
	}
}

func heapMiB() uint64 {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc >> 20
}

func TestStreamedOutputIsReleased(t *testing.T) {
	for name, src := range map[string]string{
		"popen": `
			local p = io.popen("head -c 100000000 /dev/zero")
			sleep() report()
			local n = 0
			for s in function() return p:read(65536) end do n = n + #s end
			report()
			local ok = p:close()
			return n, ok`,
		"spawn": `
			local p = exec.spawn("head", "-c", "100000000", "/dev/zero")
			local n = 0
			for s in function() return p:read() end do n = n + #s end
			report()
			return n, p:wait().success`,
	} {
		t.Run(name, func(t *testing.T) {
			v := newProcessVM(t, vm.NewDefaultProcessProvider())
			base := heapMiB()
			v.SetGlobal("sleep", vm.NewNativeFunc(func(*vm.VM) int {
				time.Sleep(300 * time.Millisecond)
				return 0
			}))
			v.SetGlobal("report", vm.NewNativeFunc(func(*vm.VM) int {
				if h := heapMiB(); h > base+16 {
					t.Errorf("heap grew from %d MiB to %d MiB", base, h)
				}
				return 0
			}))
			if got := strings.Join(runProcessLua(t, v, src), " "); got != "100000000 true" {
				t.Errorf("got %q", got)
			}
		})
	}
}

// A spawned process may write any amount before anybody reads it: waiting first
// and reading afterwards returns everything.
func TestSpawnWaitBeforeReading(t *testing.T) {
	expectProcessLua(t, `
		local p = exec.spawn("sh", "-c", "seq 1 100000; seq 1 100000 >&2")
		local code = p:wait().code
		local n, last = 0
		for l in p:readlines() do n = n + 1; last = l end
		return code, n, last, p:stderr()`, "0 100000 100000 1")
}

// swapStdio points the host's standard streams at files for one test and
// returns a function reading back what was written to stdout and stderr.
func swapStdio(t *testing.T, input string) func() (string, string) {
	t.Helper()
	dir := t.TempDir()
	inPath := filepath.Join(dir, "in")
	if err := os.WriteFile(inPath, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(inPath)
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	errf, err := os.Create(filepath.Join(dir, "err"))
	if err != nil {
		t.Fatal(err)
	}
	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = in, out, errf
	t.Cleanup(func() {
		os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr
		in.Close()
		out.Close()
		errf.Close()
	})
	return func() (string, string) {
		o, _ := os.ReadFile(out.Name())
		e, _ := os.ReadFile(errf.Name())
		return string(o), string(e)
	}
}

func TestPopenAndExecuteInheritHostStreams(t *testing.T) {
	output := swapStdio(t, "one\ntwo\n")
	// dash reads its input byte by byte, leaving the rest to the next command.
	expectProcessLua(t, `
		local w = io.popen("cat", "w")
		w:write("through cat\n")
		w:close()
		local r = io.popen("read x; echo $x; echo oops >&2")
		local got = r:read("l")
		r:close()
		os.execute("cat")
		return got`, "one")
	stdout, stderr := output()
	if stdout != "through cat\ntwo\n" || stderr != "oops\n" {
		t.Errorf("stdout %q, stderr %q", stdout, stderr)
	}
}

func TestHostStreamsAreNotInheritedUnasked(t *testing.T) {
	output := swapStdio(t, "secret\n")
	expectProcessLua(t, `
		local r = exec.run("sh", "-c", "cat; echo e >&2")
		return "[" .. r.stdout .. "]", r.stderr == "e\n"`, "[] true")
	if ok, _, _ := vm.NewDefaultExecProvider().Execute(context.Background(), "cat"); !ok {
		t.Error("cat failed")
	}
	if stdout, stderr := output(); stdout != "" || stderr != "" {
		t.Errorf("stdout %q, stderr %q", stdout, stderr)
	}
}

// plainProcess hides everything but the LuaProcess methods, as a host's own
// implementation of the interface would.
type plainProcess struct{ vm.LuaProcess }

type plainProvider struct{ opts []vm.ProcessOptions }

func (p *plainProvider) Spawn(ctx context.Context, cmd string, args []string, opts vm.ProcessOptions) (vm.LuaProcess, error) {
	p.opts = append(p.opts, opts)
	proc, err := vm.NewDefaultProcessProvider().Spawn(ctx, cmd, args, opts)
	if err != nil {
		return nil, err
	}
	return plainProcess{proc}, nil
}

func TestCustomProcessWithoutLifecycle(t *testing.T) {
	provider := &plainProvider{}
	v := newProcessVM(t, provider)
	got := strings.Join(runProcessLua(t, v, `
		local p = io.popen("seq 1 100000")
		p:read("l")
		local ok = p:close()
		local s = exec.spawn("sh", "-c", "sleep 0.1; echo hi", {timeout = 10000})
		local line, code = s:readline(), s:wait().code
		do local c <close> = exec.spawn("sleep", "15") end
		return ok, line, code`), " ")
	if got != "true hi 0" {
		t.Errorf("got %q", got)
	}
	if o := provider.opts[0]; !o.InheritStdin || !o.InheritStderr || o.InheritStdout {
		t.Errorf("popen options %+v", o)
	}
	if o := provider.opts[1]; o.InheritStdin || o.InheritStdout || o.InheritStderr || o.OutputLimit != 0 {
		t.Errorf("spawn options %+v", o)
	}
}

// waitGoroutines collects garbage until at most max goroutines are left.
func waitGoroutines(t *testing.T, max int) {
	t.Helper()
	n := 0
	for i := 0; i < 100; i++ {
		runtime.GC()
		if n = runtime.NumGoroutine(); n <= max {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("%d goroutines left, want at most %d", n, max)
}

func TestDroppedProcessHandlesAreReleased(t *testing.T) {
	base := runtime.NumGoroutine()
	func() {
		v := newProcessVM(t, vm.NewDefaultProcessProvider())
		runProcessLua(t, v, `
			for i = 1, 20 do local p = exec.spawn("cat") end
			for i = 1, 5 do local p = exec.spawn("cat", {timeout = 3600000}) end
			for i = 1, 5 do io.popen("yes") end`)
	}()
	waitGoroutines(t, base+2)
}

// Dropping the handle must not end a process that was started to run on its
// own, even one that keeps writing.
func TestDroppedProcessRunsToCompletion(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "marker")
	v := newProcessVM(t, vm.NewDefaultProcessProvider())
	v.SetGlobal("marker", vm.NewString(marker))
	runProcessLua(t, v, `
		exec.spawn("sh", "-c", 'sleep 0.5; seq 1 50000; echo done > "$0"', marker)`)
	for i := 0; i < 200; i++ {
		runtime.GC()
		if data, _ := os.ReadFile(marker); string(data) == "done\n" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("process did not complete")
}

func TestLineIteratorsKeepHandleAlive(t *testing.T) {
	const cmd = `for i in 1 2 3 4 5 6; do echo $i; sleep 0.02; done`
	v := newProcessVM(t, vm.NewDefaultProcessProvider())
	v.SetGlobal("cmd", vm.NewString(cmd))
	got := strings.Join(runProcessLua(t, v, `
		local function count(...)
			local n = 0
			for l in ... do
				local a, b, c, d, e, f = {}, {}, {}, {}, {}, {}
				collectgarbage() collectgarbage()
				n = n + 1
			end
			return n
		end
		return count(io.popen(cmd):lines()), count(exec.spawn("sh", "-c", cmd):readlines())`), " ")
	if got != "6 6" {
		t.Errorf("got %q", got)
	}
}

func TestProcessToBeClosed(t *testing.T) {
	start := time.Now()
	expectProcessLua(t, `
		local p
		do
			local c <close> = exec.spawn("sleep", "15")
			p = c
		end
		local q
		do
			local c <close> = exec.spawn("sh", "-c", "exit 4")
			c:wait()
			q = c
		end
		return p:is_complete(), p:wait().signal, q:exit_code()`, "true 9 4")
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %v", d)
	}
}

// TestExecuteWithoutContext checks that os.execute works on a VM whose context
// is nil, which means the same as context.Background().
func TestExecuteWithoutContext(t *testing.T) {
	swapStdio(t, "typed\n")
	v := newProcessVM(t, vm.NewDefaultProcessProvider())
	v.SetContext(nil)
	src := `return select(3, os.execute('read x; test "$x" = typed && exit 3'))`
	if got := strings.Join(runProcessLua(t, v, src), " "); got != "3" {
		t.Errorf("got %q, want the command to read the host's stdin and exit with 3", got)
	}
}
