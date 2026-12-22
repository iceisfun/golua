package vm

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

// LuaExecProvider is a capability interface for sandboxed command execution.
// When provided to a VM, os.execute becomes available.
type LuaExecProvider interface {
	// Execute runs a shell command and returns the result.
	// If command is empty, returns (true, "exit", 0) to indicate a shell is available.
	// Otherwise returns (ok, exitType, exitCode) where:
	//   - ok is true if the command exited with code 0
	//   - exitType is "exit" for normal termination or "signal" for signal termination
	//   - exitCode is the exit code or signal number
	Execute(ctx context.Context, command string) (ok bool, exitType string, exitCode int)
}

type hostStdinKey struct{}

// WithHostStdin returns a context that asks a LuaExecProvider to connect the
// command's stdin to the host process's stdin. os.execute passes such a context
// to Execute, as C system() leaves stdin inherited. A provider that wraps
// another one can refuse the request by passing on WithoutHostStdin(ctx).
//
// A nil ctx, such as that of a VM without a context, is taken as
// context.Background() by these functions and by DefaultExecProvider.
func WithHostStdin(ctx context.Context) context.Context {
	return context.WithValue(orBackground(ctx), hostStdinKey{}, true)
}

// WithoutHostStdin returns a context that withdraws a WithHostStdin request.
func WithoutHostStdin(ctx context.Context) context.Context {
	return context.WithValue(orBackground(ctx), hostStdinKey{}, false)
}

func orBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// HostStdinRequested reports whether ctx carries a WithHostStdin request.
func HostStdinRequested(ctx context.Context) bool {
	want, _ := orBackground(ctx).Value(hostStdinKey{}).(bool)
	return want
}

// DefaultExecProvider implements LuaExecProvider using os/exec.
// Commands are run via "sh -c <command>".
type DefaultExecProvider struct{}

// NewDefaultExecProvider creates a new DefaultExecProvider.
func NewDefaultExecProvider() *DefaultExecProvider {
	return &DefaultExecProvider{}
}

// Execute runs a command via sh -c with the host's stdout and stderr. Its stdin
// is the host's when ctx asks for that (see WithHostStdin), else the null device.
func (p *DefaultExecProvider) Execute(ctx context.Context, command string) (bool, string, int) {
	if command == "" {
		return true, "exit", 0
	}

	cmd := exec.CommandContext(orBackground(ctx), "sh", "-c", command)
	if HostStdinRequested(ctx) {
		cmd.Stdin = os.Stdin
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
				if status.Signaled() {
					return false, "signal", int(status.Signal())
				}
				return false, "exit", status.ExitStatus()
			}
			return false, "exit", exitErr.ExitCode()
		}
		// Command not found or other error
		return false, "exit", 127
	}
	return true, "exit", 0
}
