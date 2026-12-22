package vm

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// LuaProcessProvider is a capability interface for spawning and managing
// external processes. When provided to a VM, the exec module becomes available.
//
// This is distinct from LuaExecProvider (exec_provider.go), which provides
// synchronous shell execution for os.execute. LuaProcessProvider enables
// modern process control: streaming I/O, stdin interaction, and timed waits.
type LuaProcessProvider interface {
	// Spawn starts a new process. The context controls cancellation.
	// cmd is the executable path/name, args are command-line arguments.
	Spawn(ctx context.Context, cmd string, args []string, opts ProcessOptions) (LuaProcess, error)
}

// ProcessOptions configures how a process is spawned.
type ProcessOptions struct {
	// Env replaces the child environment when non-nil.
	Env map[string]string
	// Dir sets the child working directory when non-empty.
	Dir string
	// Stdin creates a writable stdin pipe for the child.
	Stdin bool
	// Stdout captures stdout for Read and ReadLine.
	Stdout bool
	// Stderr captures stderr for ReadStderr and ReadStderrLine.
	Stderr bool
	// MergeStderr routes stderr into stdout instead of exposing a separate stream.
	MergeStderr bool

	// InheritStdin connects the child's stdin to the host process's stdin when
	// Stdin is false. InheritStdout and InheritStderr do the same for output
	// streams that are not captured. A stream that is neither piped nor
	// inherited is connected to the null device.
	//
	// io.popen sets these for the streams it does not pipe, as C popen leaves
	// them; the exec module never does. A host that does not want children of
	// io.popen to share its streams can wrap Spawn and clear them.
	InheritStdin  bool
	InheritStdout bool
	InheritStderr bool

	// OutputLimit bounds how many captured bytes are held per stream ahead of
	// the reader. Once that much is unread the child is left to block on its
	// full pipe. Wait and WaitTimeout lift the bound, so waiting for a process
	// whose output nobody reads still returns. Zero means no bound.
	OutputLimit int
}

// LuaProcess represents a running or completed external process.
type LuaProcess interface {
	// Read reads from captured stdout.
	Read([]byte) (int, error)
	// ReadLine reads a single line from captured stdout.
	ReadLine() (string, error)
	// Write writes to the process stdin pipe.
	Write([]byte) (int, error)
	// CloseStdin closes the process stdin pipe.
	CloseStdin() error
	// Wait blocks until the process completes and returns its final result.
	Wait() ProcessResult
	// WaitTimeout waits up to timeout and reports whether the process completed.
	WaitTimeout(timeout time.Duration) (ProcessResult, bool)
	// IsComplete reports whether the process has already exited.
	IsComplete() bool
	// Kill terminates the process.
	Kill() error
	// ReadStderr reads from captured stderr when stderr was requested separately.
	ReadStderr([]byte) (int, error)
	// ReadStderrLine reads a single line from captured stderr.
	ReadStderrLine() (string, error)
}

// LuaProcessLifecycle is an optional interface for a LuaProcess that can report
// its completion and let go of its streams. Processes started by
// DefaultProcessProvider implement it. The standard library falls back to the
// LuaProcess methods for a process that does not.
type LuaProcessLifecycle interface {
	// Done returns a channel that is closed when the process has completed.
	Done() <-chan struct{}
	// CloseOutput closes the read ends of the captured output streams and drops
	// what they had buffered. A child that keeps writing gets SIGPIPE or EPIPE.
	CloseOutput() error
	// Release is called when a script has dropped its last reference to the
	// process. It closes stdin and discards further output, so the process no
	// longer accumulates data, but lets it run to completion.
	Release()
}

// ProcessResult holds the outcome of a completed process.
type ProcessResult struct {
	// Success reports whether the process exited with status code 0.
	Success bool
	// Code is the exit status, or -1 when unavailable.
	Code int
	// Signal is the terminating signal number on signal-based exits.
	Signal int
}

// DefaultProcessProvider implements LuaProcessProvider using os/exec.
type DefaultProcessProvider struct{}

// NewDefaultProcessProvider creates a new DefaultProcessProvider.
func NewDefaultProcessProvider() *DefaultProcessProvider {
	return &DefaultProcessProvider{}
}

// Spawn starts a process using os/exec.
// Per Go docs, cmd.Wait() must not be called before all pipe reads complete
// (it closes the pipes). The returned process handles this by draining pipes
// in background goroutines and only calling cmd.Wait() after they finish.
func (p *DefaultProcessProvider) Spawn(ctx context.Context, cmd string, args []string, opts ProcessOptions) (LuaProcess, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	c := exec.CommandContext(ctx, cmd, args...)

	proc := &defaultProcess{
		cmd:    c,
		ctx:    ctx,
		doneCh: make(chan struct{}),
	}

	inheritsTerminal := false
	inherit := func(want, piped bool, f *os.File) bool {
		if !want || piped {
			return false
		}
		inheritsTerminal = inheritsTerminal || isTerminal(f)
		return true
	}
	if inherit(opts.InheritStdin, opts.Stdin, os.Stdin) {
		c.Stdin = os.Stdin
	}
	if inherit(opts.InheritStdout, opts.Stdout, os.Stdout) {
		c.Stdout = os.Stdout
	}
	if inherit(opts.InheritStderr, opts.Stderr || opts.MergeStderr, os.Stderr) {
		c.Stderr = os.Stderr
	}

	// Use a process group so that context cancellation kills the entire
	// process tree (e.g., sh -c "sleep 60" kills both sh and sleep). A child on
	// the host's terminal has to stay in the host's group instead: from a
	// background group it would be stopped as soon as it read the terminal, and
	// an interrupt typed there would not reach it.
	proc.ownGroup = !inheritsTerminal
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: proc.ownGroup}
	c.Cancel = proc.terminate
	// If the process group doesn't exit promptly after being killed,
	// force-close the I/O pipes so drain goroutines unblock.
	c.WaitDelay = 3 * time.Second

	if opts.Dir != "" {
		c.Dir = opts.Dir
	}
	if opts.Env != nil {
		env := make([]string, 0, len(opts.Env))
		for k, v := range opts.Env {
			env = append(env, k+"="+v)
		}
		c.Env = env
	}

	if opts.Stdin {
		stdin, err := c.StdinPipe()
		if err != nil {
			return nil, fmt.Errorf("stdin pipe: %w", err)
		}
		proc.stdin = stdin
	}

	// For stdout and stderr, we create pipes and read them in background
	// goroutines that feed data into thread-safe buffers. This ensures
	// the pipes are fully drained before cmd.Wait() is called.
	var pipeWg sync.WaitGroup

	if opts.MergeStderr && opts.Stdout {
		// Merge stderr into stdout: create a single pipe for both.
		// We use os.Pipe so we can assign both c.Stdout and c.Stderr
		// to the same write end.
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("merged pipe: %w", err)
		}
		c.Stdout = pw
		c.Stderr = pw
		proc.mergedPipeWriter = pw
		proc.stdoutPipe = newPipeBuffer(pr, opts.OutputLimit)
		pipeWg.Add(1)
		go func() {
			defer pipeWg.Done()
			proc.stdoutPipe.drain()
		}()
	} else {
		if opts.Stdout {
			stdout, err := c.StdoutPipe()
			if err != nil {
				return nil, fmt.Errorf("stdout pipe: %w", err)
			}
			proc.stdoutPipe = newPipeBuffer(stdout, opts.OutputLimit)
			pipeWg.Add(1)
			go func() {
				defer pipeWg.Done()
				proc.stdoutPipe.drain()
			}()
		}

		if opts.Stderr {
			stderr, err := c.StderrPipe()
			if err != nil {
				return nil, fmt.Errorf("stderr pipe: %w", err)
			}
			proc.stderrPipe = newPipeBuffer(stderr, opts.OutputLimit)
			pipeWg.Add(1)
			go func() {
				defer pipeWg.Done()
				proc.stderrPipe.drain()
			}()
		}
	}

	if err := c.Start(); err != nil {
		if proc.mergedPipeWriter != nil {
			proc.mergedPipeWriter.Close()
		}
		// Ends the drain goroutines and closes the read ends.
		proc.CloseOutput()
		return nil, err
	}

	// Close the write end of the merged pipe in the parent process.
	// The child process inherited it; our copy must be closed so the
	// read end gets EOF when the child exits.
	if proc.mergedPipeWriter != nil {
		proc.mergedPipeWriter.Close()
		proc.mergedPipeWriter = nil
	}

	// Wait for pipes to drain, then call cmd.Wait()
	go func() {
		pipeWg.Wait()
		err := c.Wait()
		proc.mu.Lock()
		proc.done = true
		proc.result = extractResult(err)
		proc.mu.Unlock()
		close(proc.doneCh)
	}()

	return proc, nil
}

// pipeBufferKeep is the largest buffer an emptied pipeBuffer holds on to, and
// the least consumed data worth copying the rest down for.
const pipeBufferKeep = 64 << 10

// pipeBuffer drains a pipe reader into a buffer that can be read concurrently.
type pipeBuffer struct {
	reader  io.ReadCloser
	mu      sync.Mutex
	buf     []byte
	pos     int  // read position
	limit   int  // unread bytes at which drain pauses; 0 = never
	waiting int  // readers blocked for more data, which drain must not pause on
	discard bool // drop incoming data
	eof     bool
	cond    *sync.Cond // any change of the fields above
}

func newPipeBuffer(r io.ReadCloser, limit int) *pipeBuffer {
	pb := &pipeBuffer{reader: r, limit: limit}
	pb.cond = sync.NewCond(&pb.mu)
	return pb
}

// drain reads from the pipe until EOF, appending to buf.
func (pb *pipeBuffer) drain() {
	defer pb.reader.Close()
	tmp := make([]byte, 4096)
	for {
		n, err := pb.reader.Read(tmp)
		pb.mu.Lock()
		if n > 0 && !pb.discard {
			pb.buf = append(pb.buf, tmp[:n]...)
		}
		if err != nil {
			pb.eof = true
		}
		pb.cond.Broadcast()
		for err == nil && pb.limit > 0 && len(pb.buf)-pb.pos >= pb.limit && pb.waiting == 0 {
			pb.cond.Wait()
		}
		pb.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// awaitMore blocks a reader until the buffer changes. Called with mu held.
func (pb *pipeBuffer) awaitMore() {
	pb.waiting++
	pb.cond.Broadcast()
	pb.cond.Wait()
	pb.waiting--
}

// consume advances the read position by n and releases consumed memory. Called
// with mu held.
func (pb *pipeBuffer) consume(n int) {
	pb.pos += n
	switch rest := pb.buf[pb.pos:]; {
	case len(rest) == 0:
		if cap(pb.buf) > pipeBufferKeep {
			pb.buf = nil
		}
		pb.buf, pb.pos = pb.buf[:0], 0
	case pb.pos >= pipeBufferKeep && pb.pos >= len(rest):
		// Copying no more than was consumed keeps the total cost linear.
		pb.buf, pb.pos = append([]byte(nil), rest...), 0
	}
	pb.cond.Broadcast()
}

// lift removes the bound on unread data.
func (pb *pipeBuffer) lift() {
	pb.mu.Lock()
	defer pb.mu.Unlock()
	pb.limit = 0
	pb.cond.Broadcast()
}

// stop closes the read end but keeps what was already read available.
func (pb *pipeBuffer) stop() {
	pb.lift()
	pb.reader.Close()
}

// discardRest drops buffered and future data while still draining the pipe.
func (pb *pipeBuffer) discardRest() {
	pb.mu.Lock()
	defer pb.mu.Unlock()
	pb.discard = true
	pb.buf, pb.pos, pb.limit = nil, 0, 0
	pb.cond.Broadcast()
}

// close drops buffered data and closes the read end, so the writer gets
// SIGPIPE or EPIPE.
func (pb *pipeBuffer) close() {
	pb.discardRest()
	pb.reader.Close()
}

// read copies available data into buf. Blocks until data is available or EOF.
func (pb *pipeBuffer) read(buf []byte) (int, error) {
	pb.mu.Lock()
	defer pb.mu.Unlock()

	for pb.pos >= len(pb.buf) && !pb.eof {
		pb.awaitMore()
	}

	if pb.pos >= len(pb.buf) {
		return 0, io.EOF
	}

	n := copy(buf, pb.buf[pb.pos:])
	pb.consume(n)
	return n, nil
}

// readLine reads until newline or EOF. Strips trailing \n and \r\n.
func (pb *pipeBuffer) readLine() (string, error) {
	pb.mu.Lock()
	defer pb.mu.Unlock()

	for {
		// Search for newline in available data
		start := pb.pos
		for i := pb.pos; i < len(pb.buf); i++ {
			if pb.buf[i] == '\n' {
				line := string(pb.buf[start:i])
				if len(line) > 0 && line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}
				pb.consume(i + 1 - start)
				return line, nil
			}
		}

		if pb.eof {
			// Return remaining data without newline
			if pb.pos < len(pb.buf) {
				line := string(pb.buf[pb.pos:])
				pb.consume(len(pb.buf) - pb.pos)
				return line, io.EOF
			}
			return "", io.EOF
		}

		pb.awaitMore()
	}
}

func extractResult(err error) ProcessResult {
	if err == nil {
		return ProcessResult{Success: true, Code: 0}
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		status := exitErr.Sys().(syscall.WaitStatus)
		if status.Signaled() {
			return ProcessResult{
				Success: false,
				Code:    -1,
				Signal:  int(status.Signal()),
			}
		}
		return ProcessResult{
			Success: false,
			Code:    status.ExitStatus(),
		}
	}
	return ProcessResult{Success: false, Code: -1}
}

// defaultProcess implements LuaProcess backed by os/exec.
type defaultProcess struct {
	cmd              *exec.Cmd
	ownGroup         bool // the child leads its own process group
	ctx              context.Context
	stdin            io.WriteCloser
	stdoutPipe       *pipeBuffer
	stderrPipe       *pipeBuffer
	mergedPipeWriter *os.File // write end of merged pipe, closed after Start()
	doneCh           chan struct{}
	mu               sync.Mutex
	done             bool
	result           ProcessResult
}

func (p *defaultProcess) Read(buf []byte) (int, error) {
	if p.stdoutPipe == nil {
		return 0, io.EOF
	}
	return p.stdoutPipe.read(buf)
}

func (p *defaultProcess) ReadLine() (string, error) {
	if p.stdoutPipe == nil {
		return "", io.EOF
	}
	return p.stdoutPipe.readLine()
}

func (p *defaultProcess) Write(data []byte) (int, error) {
	if p.stdin == nil {
		return 0, fmt.Errorf("stdin not available")
	}
	return p.stdin.Write(data)
}

func (p *defaultProcess) CloseStdin() error {
	if p.stdin == nil {
		return fmt.Errorf("stdin not available")
	}
	return p.stdin.Close()
}

func (p *defaultProcess) Wait() ProcessResult {
	p.eachOutput((*pipeBuffer).lift)
	<-p.doneCh
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.result
}

func (p *defaultProcess) WaitTimeout(timeout time.Duration) (ProcessResult, bool) {
	p.eachOutput((*pipeBuffer).lift)
	select {
	case <-p.doneCh:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.result, true
	case <-time.After(timeout):
		return ProcessResult{}, false
	}
}

func (p *defaultProcess) IsComplete() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

func (p *defaultProcess) Kill() error {
	if p.cmd.Process == nil {
		return fmt.Errorf("process not started")
	}
	return p.terminate()
}

// terminate kills the process, with its whole group when it has its own.
func (p *defaultProcess) terminate() error {
	if p.ownGroup {
		err := syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		// Nobody may be left to read a bounded stream; let it reach EOF.
		p.eachOutput((*pipeBuffer).lift)
		return err
	}
	err := p.cmd.Process.Kill()
	// Descendants survive in the host's group and may hold the pipes open, so
	// waiting for EOF could take as long as they live.
	p.eachOutput((*pipeBuffer).stop)
	return err
}

func (p *defaultProcess) eachOutput(f func(*pipeBuffer)) {
	if p.stdoutPipe != nil {
		f(p.stdoutPipe)
	}
	if p.stderrPipe != nil {
		f(p.stderrPipe)
	}
}

// Done implements LuaProcessLifecycle.
func (p *defaultProcess) Done() <-chan struct{} { return p.doneCh }

// CloseOutput implements LuaProcessLifecycle.
func (p *defaultProcess) CloseOutput() error {
	p.eachOutput((*pipeBuffer).close)
	return nil
}

// Release implements LuaProcessLifecycle.
func (p *defaultProcess) Release() {
	if p.stdin != nil {
		p.stdin.Close()
	}
	p.eachOutput((*pipeBuffer).discardRest)
}

// isTerminal reports whether f looks like a terminal: a character device other
// than the null device.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(info, null)
}

func (p *defaultProcess) ReadStderr(buf []byte) (int, error) {
	if p.stderrPipe == nil {
		return 0, io.EOF
	}
	return p.stderrPipe.read(buf)
}

func (p *defaultProcess) ReadStderrLine() (string, error) {
	if p.stderrPipe == nil {
		return "", io.EOF
	}
	return p.stderrPipe.readLine()
}
