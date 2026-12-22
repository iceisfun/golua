package vm

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/iceisfun/golua/v2/compiler"
)

// DefaultMaxCallDepth is the default call depth limit. It produces a
// catchable Lua "stack overflow" error before recursion can exhaust the
// Go goroutine stack (golua's interpreter recurses the Go stack once per
// Lua call). Empirically the uncatchable Go-stack crash sits at ~120k
// frames safe / ~250k fatal; reference Lua handles ~200k. 10000 covers
// essentially all real recursive code with a ~12x safety margin against
// a process crash. Embedders whose workload needs deeper recursion can
// raise Limits.MaxCallDepth per-VM (a true fix is a trampolined VM loop).
const DefaultMaxCallDepth = 10000

// maxCCalls mirrors reference Lua's LUAI_MAXCCALLS: the number of nested C
// calls (here, a chain of coroutine.close invocations driven from __close
// handlers) before a "C stack overflow" is raised. Reference Lua overflows
// at ~200 such levels.
const maxCCalls = 200

// DefaultMaxStackSlots is the default stack slot limit, matching Lua 5.4's
// LUAI_MAXSTACK. Prevents a single unpack or deep call chain from allocating
// unbounded memory.
const DefaultMaxStackSlots = 1000000

// DefaultMaxMetaDepth is the default __index/__newindex chain depth limit,
// matching Lua 5.4's MAXTAGLOOP. This is a safety bound to prevent infinite
// loops from metatable cycles, not a semantic limit.
const DefaultMaxMetaDepth = 2000

// MaxCallChainDepth is the maximum number of __call metamethod resolutions
// allowed for a single function call expression. This matches Lua 5.5's
// limit (0xf stored in a 4-bit counter). When exceeded, a "'__call' chain
// too long" error is raised.
const MaxCallChainDepth = 15

// Limits configures execution limits for the VM.
// Zero values mean the default for MaxCallDepth, MaxStackSlots, MaxMetaDepth and
// CompilerLimits, and no limit or off for the other fields.
//
// The limits are best effort: they stop runaway scripts, but do not bound the
// heap and are not a security boundary against hostile code.
//
// MaxInstructions is a budget for a VM AND every coroutine descended from it,
// not a per-VM allowance: the checkpoint visits of the VM and of all its
// coroutines are charged to one shared counter, so a script cannot buy more
// work by spawning coroutines. Because that counter is family-wide,
// VM.InstructionCount on any member reports the family's consumption and
// VM.ResetInstructionCount on any member clears the family's budget.
type Limits struct {
	MaxCallDepth    int                     // Maximum call stack depth (0 = DefaultMaxCallDepth, negative = unlimited)
	MaxStackSlots   int                     // Maximum stack slots (0 = DefaultMaxStackSlots, negative = unlimited)
	MaxInstructions int64                   // Maximum checkpoint visits, shared by the whole coroutine family (0 = unlimited)
	MaxMetaDepth    int                     // Maximum __index/__newindex chain depth (0 = DefaultMaxMetaDepth)
	MinGCInterval   time.Duration           // Minimum interval between Lua-triggered GC (0 = no limit, negative = disable)
	GCStepInterval  int                     // Run runtime.GC() every N instructions (0 = off)
	CompilerLimits  compiler.CompilerLimits // Compiler limits passed to load()/dofile() (zero = defaults)
}

// VMOption is a functional option for configuring a VM.
type VMOption func(*VM)

// WithContext returns a VMOption that sets the VM's context for cooperative cancellation.
func WithContext(ctx context.Context) VMOption {
	return func(v *VM) {
		v.setContext(ctx)
	}
}

// WithLimits returns a VMOption that sets execution limits on the VM.
func WithLimits(limits Limits) VMOption {
	return func(v *VM) {
		v.setLimits(limits)
	}
}

// WithMaxMetaDepth returns a VMOption that sets the maximum __index/__newindex
// chain depth. Values <= 0 reset to the default (DefaultMaxMetaDepth).
func WithMaxMetaDepth(n int) VMOption {
	return func(v *VM) {
		if n <= 0 {
			v.limits.MaxMetaDepth = 0
		} else {
			v.limits.MaxMetaDepth = n
		}
	}
}

// WithCaptureOutput returns a VMOption that enables output capture.
// When enabled, Print() appends to an internal buffer instead of writing to stdout.
// Use OutputLines() to retrieve captured output.
func WithCaptureOutput(capture bool) VMOption {
	return func(v *VM) {
		v.captureOutput = capture
		if capture && v.outputLines == nil {
			buf := make([]string, 0, 64)
			v.outputLines = &buf
		}
	}
}

// Print writes a line to the print provider, captured output buffer, or stdout.
// When a LuaPrintProvider is set, output is routed to it exclusively.
// Otherwise, falls back to the capture buffer (if enabled) or stdout.
func (vm *VM) Print(line string) {
	if vm.printProvider != nil {
		vm.printProvider.Print(vm.ctx, line)
		return
	}
	if vm.captureOutput && vm.outputLines != nil {
		*vm.outputLines = append(*vm.outputLines, line)
		return
	}
	fmt.Println(line)
}

// Warn writes a warning message to the print provider or stderr.
// When a LuaPrintProvider is set, output is routed to it exclusively.
// Otherwise, falls back to stderr.
func (vm *VM) Warn(msg string) {
	if vm.printProvider != nil {
		vm.printProvider.Warn(vm.ctx, msg)
		return
	}
	fmt.Fprintln(os.Stderr, msg)
}

// OutputLines returns all captured output lines.
func (vm *VM) OutputLines() []string {
	if vm.outputLines == nil {
		return nil
	}
	return *vm.outputLines
}

// LastOutput returns the most recent captured output line, or "" if none.
func (vm *VM) LastOutput() string {
	if vm.outputLines == nil || len(*vm.outputLines) == 0 {
		return ""
	}
	return (*vm.outputLines)[len(*vm.outputLines)-1]
}

// ClearOutput clears all captured output lines.
func (vm *VM) ClearOutput() {
	if vm.outputLines != nil {
		*vm.outputLines = (*vm.outputLines)[:0]
	}
}
