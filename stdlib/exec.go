package stdlib

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"time"

	"github.com/iceisfun/golua/v2/vm"
)

// execState holds per-VM process handle tables created when the exec module is first used.
type execState struct {
	meta    *vm.Table // metatable for process handle userdata
	methods *vm.Table // methods table (__index target)
}

// getExecState returns the per-VM execState, creating it on first call.
func getExecState(v *vm.VM) *execState {
	if s := v.InternalState("exec"); s != nil {
		return s.(*execState)
	}

	methods := vm.NewEmptyTable()
	methods.SetString("read", vm.NewNativeFunc(processRead))
	methods.SetString("readline", vm.NewNativeFunc(processReadLine))
	methods.SetString("readlines", vm.NewNativeFunc(processReadLines))
	methods.SetString("write", vm.NewNativeFunc(processWrite))
	methods.SetString("close_stdin", vm.NewNativeFunc(processCloseStdin))
	methods.SetString("wait", vm.NewNativeFunc(processWait))
	methods.SetString("is_complete", vm.NewNativeFunc(processIsComplete))
	methods.SetString("kill", vm.NewNativeFunc(processKill))
	methods.SetString("exit_code", vm.NewNativeFunc(processExitCode))
	methods.SetString("stderr", vm.NewNativeFunc(processStderr))

	meta := vm.NewEmptyTable()
	meta.SetString(vm.MetaName, vm.NewString("PROCESS*"))
	meta.SetString(vm.MetaIndex, vm.NewTable(methods))
	meta.SetString(vm.MetaTostring, vm.NewNativeFunc(processToString))
	meta.SetString(vm.MetaClose, vm.NewNativeFunc(processClose))

	s := &execState{meta: meta, methods: methods}
	v.SetInternalState("exec", s)
	return s
}

// processHandle is the Go data stored inside a process userdata value.
type processHandle struct {
	proc     vm.LuaProcess
	waited   bool
	result   vm.ProcessResult
	stdinOk  bool
	stdoutOk bool
	stderrOk bool
	cancel   context.CancelFunc // releases the timeout timer, killing a live process
}

// completed releases the process's timeout, if any. It must only be called once
// the process has completed.
func (ph *processHandle) completed() {
	if ph.cancel != nil {
		ph.cancel()
	}
}

func makeProcessHandle(v *vm.VM, proc vm.LuaProcess, opts vm.ProcessOptions, cancel context.CancelFunc) vm.Value {
	ph := &processHandle{
		proc:     proc,
		stdinOk:  opts.Stdin,
		stdoutOk: opts.Stdout,
		stderrOk: opts.Stderr,
		cancel:   cancel,
	}
	if p, ok := proc.(vm.LuaProcessLifecycle); ok {
		if cancel != nil {
			go func() {
				<-p.Done()
				cancel()
			}()
		}
		// Let go of the streams of a process no script can reach any more. The
		// process itself runs on, as a script may start one and forget it. This
		// is a Go finalizer rather than a __gc because it needs nothing from
		// the VM, and iterators from p:readlines() keep the handle alive.
		runtime.SetFinalizer(ph, func(ph *processHandle) { go p.Release() })
	}
	return vm.NewUserdataValueUV(ph, getExecState(v).meta, 0)
}

func getProcessHandle(v *vm.VM, val vm.Value, funcName string) *processHandle {
	ud := val.AsUserdata()
	if ud == nil {
		panic(fmt.Sprintf("bad argument #1 to '%s' (PROCESS* expected, got %s)", funcName, argTypeName(v, val)))
	}
	ph, ok := ud.Data.(*processHandle)
	if !ok {
		panic(fmt.Sprintf("bad argument #1 to '%s' (PROCESS* expected)", funcName))
	}
	return ph
}

// openExec registers the exec module if a ProcessProvider is set.
func openExec(v *vm.VM) {
	provider := v.ProcessProvider()
	if provider == nil {
		return
	}

	execTable := vm.NewEmptyTable()
	execTable.SetString("run", vm.NewNativeFunc(makeExecRun(v, provider)))
	execTable.SetString("spawn", vm.NewNativeFunc(makeExecSpawn(v, provider)))
	execTable.SetString("run_shell", vm.NewNativeFunc(makeExecRunShell(v, provider)))

	v.SetGlobal("exec", vm.NewTable(execTable))
}

// extractExecOpts checks if the last argument is an options table.
// Returns the options table (or nil) and the adjusted argument count
// (excluding the options table from the string args).
func extractExecOpts(v *vm.VM, argc int) (vm.LuaTable, int) {
	if argc < 1 {
		return nil, argc
	}
	last := v.Get(argc)
	if last.IsTable() {
		return last.AsTable(), argc - 1
	}
	return nil, argc
}

// execOpts holds parsed Lua options including fields that don't map
// directly to ProcessOptions (e.g. timeout).
type execOpts struct {
	timeout time.Duration // 0 = no timeout
}

// applyExecOpts reads Lua option fields from the options table into
// ProcessOptions and returns additional options (timeout).
func applyExecOpts(optsTable vm.LuaTable, opts *vm.ProcessOptions) execOpts {
	var extra execOpts
	if optsTable == nil {
		return extra
	}

	// merge_stderr
	mergeStderr := optsTable.Get(vm.NewString("merge_stderr"))
	if mergeStderr.IsBool() && mergeStderr.AsBool() {
		opts.MergeStderr = true
	}

	// cwd
	cwd := optsTable.Get(vm.NewString("cwd"))
	if cwd.IsString() {
		opts.Dir = cwd.AsString()
	}

	// env
	envVal := optsTable.Get(vm.NewString("env"))
	if envVal.IsTable() {
		envTable := envVal.AsTable()
		envMap := make(map[string]string)
		key := vm.Nil
		for {
			nextKey, val, err := envTable.Next(key)
			if err != nil || nextKey.IsNil() {
				break
			}
			if nextKey.IsString() {
				envMap[nextKey.AsString()] = vm.ValueToString(val)
			}
			key = nextKey
		}
		opts.Env = envMap
	}

	// timeout (milliseconds)
	timeoutVal := optsTable.Get(vm.NewString("timeout"))
	if !timeoutVal.IsNil() {
		if ms, ok := timeoutVal.ToInt(); ok && ms > 0 {
			extra.timeout = time.Duration(min(ms, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond
		}
	}

	return extra
}

// exec.run(cmd, arg1, arg2, ..., [opts]) -> {success, code, stdout, stderr}
func makeExecRun(luaVM *vm.VM, provider vm.LuaProcessProvider) vm.NativeFunc {
	return func(v *vm.VM) int {
		argc := v.ArgCount()
		if argc < 1 {
			panic("bad argument #1 to 'exec.run' (string expected, got no value)")
		}
		optsTable, argEnd := extractExecOpts(v, argc)
		cmd := checkString(v, 1, "exec.run")
		args := make([]string, 0, argEnd-1)
		for i := 2; i <= argEnd; i++ {
			args = append(args, checkString(v, i, "exec.run"))
		}

		ctx := v.Context()

		opts := vm.ProcessOptions{
			Stdout: true,
			Stderr: true,
		}
		extra := applyExecOpts(optsTable, &opts)
		if opts.MergeStderr {
			opts.Stderr = false
		}
		if extra.timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, extra.timeout)
			defer cancel()
		}
		proc, err := provider.Spawn(ctx, cmd, args, opts)
		if err != nil {
			panic(fmt.Sprintf("exec.run: %s", err.Error()))
		}

		// Read all stdout (includes stderr when merged)
		stdout := readAll(proc)
		// Read all stderr (empty when merged)
		stderr := readAllStderr(proc)

		result := proc.Wait()

		// Build result table
		tbl := vm.NewEmptyTable()
		tbl.SetString("success", vm.NewBool(result.Success))
		tbl.SetString("code", vm.NewInt(int64(result.Code)))
		tbl.SetString("stdout", vm.NewString(stdout))
		tbl.SetString("stderr", vm.NewString(stderr))

		v.Set(0, vm.NewTable(tbl))
		return 1
	}
}

// exec.spawn(cmd, arg1, arg2, ..., [opts]) -> process
func makeExecSpawn(luaVM *vm.VM, provider vm.LuaProcessProvider) vm.NativeFunc {
	return func(v *vm.VM) int {
		argc := v.ArgCount()
		if argc < 1 {
			panic("bad argument #1 to 'exec.spawn' (string expected, got no value)")
		}
		optsTable, argEnd := extractExecOpts(v, argc)
		cmd := checkString(v, 1, "exec.spawn")
		args := make([]string, 0, argEnd-1)
		for i := 2; i <= argEnd; i++ {
			args = append(args, checkString(v, i, "exec.spawn"))
		}

		ctx := v.Context()

		opts := vm.ProcessOptions{
			Stdin:  true,
			Stdout: true,
			Stderr: true,
		}
		extra := applyExecOpts(optsTable, &opts)
		if opts.MergeStderr {
			opts.Stderr = false
		}
		var cancel context.CancelFunc
		if extra.timeout > 0 {
			// For spawn, the timeout context auto-kills the process
			// when it expires (via exec.CommandContext). The process outlives
			// this call, so the context must too: it is cancelled when the
			// process completes.
			ctx, cancel = context.WithTimeout(ctx, extra.timeout)
		}
		proc, err := provider.Spawn(ctx, cmd, args, opts)
		if err != nil {
			if cancel != nil {
				cancel()
			}
			panic(fmt.Sprintf("exec.spawn: %s", err.Error()))
		}

		v.Set(0, makeProcessHandle(v, proc, opts, cancel))
		return 1
	}
}

// exec.run_shell(cmdline, [opts]) -> {success, code, stdout, stderr}
func makeExecRunShell(luaVM *vm.VM, provider vm.LuaProcessProvider) vm.NativeFunc {
	return func(v *vm.VM) int {
		if v.ArgCount() < 1 {
			panic("bad argument #1 to 'exec.run_shell' (string expected, got no value)")
		}
		cmdline := checkString(v, 1, "exec.run_shell")

		// Check for options table as second argument
		var optsTable vm.LuaTable
		if v.ArgCount() >= 2 && v.Get(2).IsTable() {
			optsTable = v.Get(2).AsTable()
		}

		ctx := v.Context()

		opts := vm.ProcessOptions{
			Stdout: true,
			Stderr: true,
		}
		extra := applyExecOpts(optsTable, &opts)
		if opts.MergeStderr {
			opts.Stderr = false
		}
		if extra.timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, extra.timeout)
			defer cancel()
		}
		proc, err := provider.Spawn(ctx, "sh", []string{"-c", cmdline}, opts)
		if err != nil {
			panic(fmt.Sprintf("exec.run_shell: %s", err.Error()))
		}

		stdout := readAll(proc)
		stderr := readAllStderr(proc)
		result := proc.Wait()

		tbl := vm.NewEmptyTable()
		tbl.SetString("success", vm.NewBool(result.Success))
		tbl.SetString("code", vm.NewInt(int64(result.Code)))
		tbl.SetString("stdout", vm.NewString(stdout))
		tbl.SetString("stderr", vm.NewString(stderr))

		v.Set(0, vm.NewTable(tbl))
		return 1
	}
}

// Process methods

// p:read() -> string or nil
func processRead(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "process:read")
	buf := make([]byte, 4096)
	n, err := ph.proc.Read(buf)
	if err != nil || n == 0 {
		v.Set(0, vm.Nil)
		return 1
	}
	v.Set(0, vm.NewString(string(buf[:n])))
	return 1
}

// p:readline() -> string or nil
func processReadLine(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "process:readline")
	line, err := ph.proc.ReadLine()
	if err != nil && len(line) == 0 {
		v.Set(0, vm.Nil)
		return 1
	}
	v.Set(0, vm.NewString(line))
	return 1
}

// p:readlines() -> iterator function
func processReadLines(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "process:readlines")
	iter := func(v *vm.VM) int {
		line, err := ph.proc.ReadLine()
		if err != nil && len(line) == 0 {
			v.Set(0, vm.Nil)
			return 1
		}
		v.Set(0, vm.NewString(line))
		return 1
	}
	v.Set(0, vm.NewNativeFunc(iter))
	return 1
}

// p:write(data) -> process (for chaining)
func processWrite(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "process:write")
	data := checkString(v, 2, "process:write")
	_, err := ph.proc.Write([]byte(data))
	if err != nil {
		panic(fmt.Sprintf("process:write: %s", err.Error()))
	}
	v.Set(0, v.Get(1)) // return self for chaining
	return 1
}

// p:close_stdin()
func processCloseStdin(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "process:close_stdin")
	if err := ph.proc.CloseStdin(); err != nil {
		panic(fmt.Sprintf("process:close_stdin: %s", err.Error()))
	}
	return 0
}

// p:wait(ms?) -> result table [, done boolean]
func processWait(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "process:wait")

	// Check for timeout argument
	timeoutArg := v.Get(2)
	if !timeoutArg.IsNil() {
		ms, ok := timeoutArg.ToInt()
		if !ok {
			panic("bad argument #2 to 'process:wait' (number expected)")
		}
		result, done := ph.proc.WaitTimeout(time.Duration(ms) * time.Millisecond)
		if !done {
			v.Set(0, vm.Nil)
			v.Set(1, vm.False)
			return 2
		}
		ph.completed()
		ph.waited = true
		ph.result = result
		v.Set(0, makeResultTable(result))
		v.Set(1, vm.True)
		return 2
	}

	result := ph.proc.Wait()
	ph.completed()
	ph.waited = true
	ph.result = result
	v.Set(0, makeResultTable(result))
	return 1
}

// p:is_complete() -> boolean
func processIsComplete(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "process:is_complete")
	done := ph.proc.IsComplete()
	if done {
		ph.completed()
	}
	v.Set(0, vm.NewBool(done))
	return 1
}

// p:kill()
func processKill(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "process:kill")
	if err := ph.proc.Kill(); err != nil {
		panic(fmt.Sprintf("process:kill: %s", err.Error()))
	}
	return 0
}

// p:exit_code() -> number or nil
func processExitCode(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "process:exit_code")
	if !ph.proc.IsComplete() {
		v.Set(0, vm.Nil)
		return 1
	}
	if !ph.waited {
		result := ph.proc.Wait()
		ph.completed()
		ph.waited = true
		ph.result = result
	}
	v.Set(0, vm.NewInt(int64(ph.result.Code)))
	return 1
}

// p:stderr() -> string or nil
func processStderr(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "process:stderr")
	line, err := ph.proc.ReadStderrLine()
	if err != nil && len(line) == 0 {
		v.Set(0, vm.Nil)
		return 1
	}
	v.Set(0, vm.NewString(line))
	return 1
}

// processClose implements __close: a process bound to a <close> variable does
// not outlive its scope. It is killed if still running, and reaped.
func processClose(v *vm.VM) int {
	ph := getProcessHandle(v, v.Get(1), "close")
	ended := ph.proc.IsComplete()
	if !ended {
		ended = ph.proc.Kill() == nil
	}
	_ = ph.proc.CloseStdin()
	if p, ok := ph.proc.(vm.LuaProcessLifecycle); ok {
		_ = p.CloseOutput()
	}
	if ended && !ph.waited {
		ph.result = ph.proc.Wait()
		ph.waited = true
		ph.completed()
	}
	return 0
}

func processToString(v *vm.VM) int {
	ud := v.Get(1).AsUserdata()
	if ud == nil {
		v.Set(0, vm.NewString("process (invalid)"))
		return 1
	}
	v.Set(0, vm.NewString(fmt.Sprintf("process: %p", ud)))
	return 1
}

// helpers

func checkString(v *vm.VM, idx int, funcName string) string {
	val := v.Get(idx)
	if val.IsString() {
		return val.AsString()
	}
	// Allow number coercion
	if val.IsNumber() {
		return vm.ValueToString(val)
	}
	panic(fmt.Sprintf("bad argument #%d to '%s' (string expected, got %s)", idx, funcName, argTypeName(v, val)))
}

func makeResultTable(result vm.ProcessResult) vm.Value {
	tbl := vm.NewEmptyTable()
	tbl.SetString("success", vm.NewBool(result.Success))
	tbl.SetString("code", vm.NewInt(int64(result.Code)))
	if result.Signal > 0 {
		tbl.SetString("signal", vm.NewInt(int64(result.Signal)))
	}
	return vm.NewTable(tbl)
}

func readAll(proc vm.LuaProcess) string {
	buf := make([]byte, 4096)
	var data []byte
	for {
		n, err := proc.Read(buf)
		if n > 0 {
			data = append(data, buf[:n]...)
		}
		if err != nil {
			break
		}
	}
	return string(data)
}

func readAllStderr(proc vm.LuaProcess) string {
	buf := make([]byte, 4096)
	var data []byte
	for {
		n, err := proc.ReadStderr(buf)
		if n > 0 {
			data = append(data, buf[:n]...)
		}
		if err != nil {
			break
		}
	}
	return string(data)
}
