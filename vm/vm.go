package vm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iceisfun/golua/v2/compiler"
)

// VM is the Lua virtual machine state. Each VM instance has its own stack,
// call stack, open upvalues, and to-be-closed variable tracking. The global
// table is shared between a parent VM and its coroutine VMs.
//
// Create a VM with [New] and execute code with [VM.Run] or [VM.ProtectedCall].
// Configure behavior with [VMOption] functions: [WithContext], [WithLimits],
// [WithCaptureOutput].
//
// Provider interfaces control access to system resources. Without providers,
// the corresponding stdlib modules (io, os, debug, chan, time, exec) are not
// registered when [stdlib.Open] is called.
type VM struct {
	stack     []Value     // Value stack
	top       int         // Top of stack (first free slot)
	callStack []callFrame // Call stack
	globals   LuaTable    // Global environment (_G)

	// Open upvalues, in the order they were captured. openUpvalueEnd is above
	// every stack index among them, so a function that captured nothing can
	// return without looking through those of its callers.
	openUpvalues   []*Upvalue
	openUpvalueEnd int

	// To-be-closed variables (stack index -> true)
	tbcVars        []int
	skipTBCCleanup bool // when true, ProtectedCall error recovery skips TBC cleanup

	// closingCoroutine is set when a coroutine is about to be force-closed by
	// coroutine.close; the CloseAllTBC pass that follows consumes it.
	// coroutineClosed is set once that pass is over: the coroutine's suspended
	// frames are then only unwinding, and no recover among them may treat the
	// panic carrying the close error as an error of its own.
	closingCoroutine bool
	coroutineClosed  bool

	// State shared with every coroutine VM of this family (see vmState).
	state *vmState

	// Coroutine support
	yieldCh     chan []Value // Channel to send yield values (nil if not in coroutine)
	resumeCh    chan []Value // Channel to receive resume values (nil if not in coroutine)
	coroutineID int          // ID of the coroutine this VM belongs to (0 if main)
	threadObj   Value        // Thread object representing this VM (for coroutine.running)
	coState     any          // Coroutine library's record for this VM (nil if main)
	// > 0 means current execution is inside a non-yieldable native callback
	// context (Lua "C-call boundary").
	nonYieldableDepth int
	// Stack of call-stack base depths captured by user-visible protected calls
	// (pcall/xpcall). Used by native libraries that need Lua-compatible behavior
	// differences between direct protected callees and nested calls.
	userProtectedBases []int
	// > 0 while pcall/xpcall is directly invoking load() as its callee.
	directProtectedLoadDepth int

	// Code loading support
	codeProvider LuaCodeProvider // Provider for loading Lua chunks (optional)
	vmID         string          // Optional identifier for this VM
	chunkName    string          // Name of the currently executing chunk

	// IO and OS provider support
	ioProvider   LuaIoProvider   // Provider for IO operations (optional)
	osProvider   LuaOsProvider   // Provider for OS operations (optional)
	execProvider LuaExecProvider // Provider for command execution (optional)
	exitHandler  LuaExitHandler  // Handler for os.exit (optional)

	// Debug provider support
	debugProvider LuaDebugProvider // Provider for diagnostic debug operations (optional)
	registry      LuaTable         // Debug registry table (created on first access)

	// Channel provider support
	chanProvider LuaChanProvider // Provider for channel operations (optional)

	// Time provider support
	timeProvider LuaTimeProvider // Provider for time operations (optional)

	// package.loadlib provider support
	loadLibProvider LuaLoadLibProvider

	// Process provider support
	processProvider LuaProcessProvider // Provider for process spawning (optional)

	// Print/warn provider support
	printProvider LuaPrintProvider // Provider for print/warn output routing (optional)

	// All registered providers for lifecycle management (Close)
	registeredProviders []any

	// Hook support
	hookFunc    Value // Hook callback function
	hookMask    byte  // Bitmask of active hook events
	hookCount   int   // Instruction count interval for count hooks
	hookCounter int   // Current counter (counts down to 0)
	inHook      bool  // Re-entrancy guard
	// hookSkipNext makes the next instruction skip line and count hooks,
	// as reference enters a generic for's first TFORCALL with
	// 'goto l_tforcall' and does not trace it.
	hookSkipNext bool
	lastHookLine int // Last line reported by line hook (-1 = none)
	lastHookPC   int // Last pc checked by line hook (for backward jump detection)

	// pending is the hint for the next Lua frame: set before calling
	// vm.call() and consumed by it.
	pending callHint
	// pendingNoHooks makes protectedCall's next native frame fire no call
	// or return hook; hostProtect sets it for its internal wrapper frame.
	pendingNoHooks bool

	// Message handler for xpcall: called inside ProtectedCall's recovery
	// BEFORE the call stack is truncated, so debug.traceback can see
	// the full stack. Set by xpcall and cleared after use.
	msgHandler       Value
	msgHandlerResult Value
	msgHandlerUsed   bool
	// disarmedMsgHandler holds the message handler while an error it has
	// already handled travels from an inner protected boundary that re-raises
	// it (gsub, sort, require, ...) to the next one. It keeps the handler from
	// running twice on that error, and lets the next boundary re-arm it for
	// errors raised by __close handlers. Nil whenever Lua code is running.
	disarmedMsgHandler Value
	lastErrorCallStack []callFrame // saved call stack from the last error
	discardErrorStack  bool        // the next protected call's snapshot is unwanted

	// inMsgHandler tracks whether we're inside an xpcall message handler.
	// When >0 and a stack overflow occurs inside a nested pcall, the pcall
	// returns "error in error handling" instead of the stack overflow error.
	// This matches Lua 5.4's luaE_checkcstack behavior where overflow inside
	// error recovery triggers LUA_ERRERR.
	inMsgHandler int

	// msgHandlerDepth, when > 0, replaces the call depth limit while a message
	// handler runs. It is kept out of limits so that it ends with the handler
	// even for a coroutine that outlives it (see InheritControls).
	msgHandlerDepth int

	// Execution control
	ctx           context.Context // nil = no cancellation checking (set through setContext)
	pollCtx       bool            // ctx can be cancelled, so CheckInterrupt has to look at it
	pollLimits    bool            // limits hold something CheckInterrupt enforces (set through setLimits)
	terminated    atomic.Bool     // Terminate() was called: unwind at the next interrupt poll
	limits        Limits          // zero values = no limit
	instrCount    int64           // only tracked when MaxInstructions > 0
	instrSynced   int64           // value of instrCount at the last budget sync
	instrBudget   *instrBudget    // instruction budget shared with the coroutine family
	callDepthBase int             // inherited call depth from parent VM (for coroutines)
	closeDepth    int             // close-chain levels this VM is in, running or suspended
	closeBase     int             // close-chain depth of the VM that runs this coroutine
	metaCallDepth int             // >0 when inside a metamethod call chain (for "C stack overflow" message)

	// GC rate limiting and mode tracking
	lastLuaGC     time.Time // Last time ProcessGcFinalizers invoked runtime.GC()
	gcCallCount   int       // Number of times runtime.GC() was actually invoked (for testing)
	gcStepCounter int       // Instruction counter for GC stepping (counts up to GCStepInterval)

	// Output capture
	captureOutput bool      // When true, Print appends to outputLines instead of writing stdout
	outputLines   *[]string // Shared captured output buffer (pointer for coroutine sharing)

	// GC finalization queue shared between root VM and its coroutines.
	gcQueue *gcQueue

	// Per-VM state bag for stdlib packages (coroutine registry, channel registry, etc.).
	// Shared between root VM and its coroutines via pointer/reference.
	internalState map[string]any
	internalMu    *sync.Mutex

	// Close hooks run when Close() is called. NOT shared with coroutine VMs.
	closeHooks []func(context.Context)

	// Pre-allocated return value buffer for OP_RETURN/OP_RETURN1.
	// Since the VM processes one instruction at a time (no concurrency),
	// this buffer can be reused across returns without allocation.
	retBuf [8]Value

	// Argument buffer reused by native calls with many arguments. Only a
	// running VM keeps one; see ReleaseArgBuffer.
	spareArgs []Value
}

// vmState holds the pieces of interpreter state that reference Lua keeps in
// global_State rather than per-thread, so that every coroutine of a VM family
// observes one copy of them, live and in both directions.
//
// golua models a coroutine as a distinct *VM, which makes the distinction
// explicit: a field on VM is per-thread (the stack, the call stack, open
// upvalues) and a field here is per-state. The type metatables are
// global_State.mt (what lua_setmetatable on a non-table value writes and
// luaT_gettmbyobj reads), the warn flag is global_State.warnf (lua_setwarnf),
// and the collectgarbage mode/running/param triple is the collector's own state
// (LUA_GCISRUNNING and friends) — so setting any of them inside a coroutine has
// to be visible to its parent, and the other way round.
//
// Like globals, this is shared without synchronisation: the VMs of one family
// take turns, they never run at once.
type vmState struct {
	// Type metatables (for string, number, bool, nil, function, thread,
	// and lightuserdata values from debug.upvalueid).
	stringMeta        LuaTable
	numberMeta        LuaTable
	boolMeta          LuaTable
	nilMeta           LuaTable
	functionMeta      LuaTable
	threadMeta        LuaTable
	lightUserdataMeta LuaTable

	warnEnabled bool // warn("@on") / warn("@off")

	gcMode    string          // "generational" (default) or "incremental"
	gcRunning bool            // whether GC is "running" (collectgarbage("isrunning"))
	gcParams  map[string]byte // encoded tunables for collectgarbage("param", ...) round-trip
}

// instrBudget is the Limits.MaxInstructions budget shared by a VM and every
// coroutine descended from it, so the configured limit bounds the TOTAL work of
// the family (the same way callDepthBase inherits the call-depth limit). Giving
// each coroutine a fresh budget lets a script spawn coroutines forever without
// ever tripping the limit.
//
// The counter on the hot path stays the plain per-VM VM.instrCount: only the
// goroutine that owns a VM ever touches it. Work is published into the shared
// total at the resume/yield/close handoffs (see VM.SyncInstructionBudget), which
// is the only place two VMs of a family meet. The total is atomic because those
// handoffs are not always ordered: a resume that gives up on a cancelled context
// abandons the coroutine goroutine, which keeps running (and keeps publishing)
// while the resumer carries on.
type instrBudget struct {
	total atomic.Int64
}

// SyncInstructionBudget publishes the instructions this VM has executed since
// its last sync into the budget shared with its coroutine family, and adopts the
// resulting family total as this VM's own count. Callers that implement
// coroutines must call it on both sides of every handoff — before passing
// control to another VM of the family and after regaining it — so that
// Limits.MaxInstructions bounds the family as a whole. It is a no-op when no
// instruction limit is configured.
//
// After a sync, InstructionCount reports the whole family's consumption, not
// just this VM's.
//
// CALLING CONTRACT — this method is NOT safe for concurrent use. Only the
// goroutine that currently owns v may call it: the shared total is atomic, but
// the per-VM counters it reads and writes are plain fields, so calling it on a
// VM another goroutine is still running tears the (count, synced) pair and can
// either double-charge the family budget or roll it backwards. Ownership of a
// coroutine's VM does not pass to a closer merely because the coroutine has
// been observed dead: a coroutine goroutine publishes its dead status before it
// finishes its own final sync (and a resume that gives up on a cancelled
// context leaves that goroutine running). Establish a happens-before edge with
// the coroutine goroutine — stdlib waits for the coroutine's done channel —
// before syncing a VM you did not run.
//
// The method is exported because the coroutine implementation lives in package
// stdlib, alongside the other cross-package handoff hooks on VM
// (CallCoroutine, ClosePendingTBC, ClearCallStack, ReleaseDeadStack). Embedders
// that do not implement their own coroutine scheduler never need to call it.
func (vm *VM) SyncInstructionBudget() {
	if vm.limits.MaxInstructions <= 0 || vm.instrBudget == nil {
		return
	}
	delta := vm.instrCount - vm.instrSynced
	if delta < 0 {
		// The count only moves backwards when the host calls
		// ResetInstructionCount, which resets the budget of the whole family.
		vm.instrBudget.total.Store(vm.instrCount)
		vm.instrSynced = vm.instrCount
		return
	}
	total := vm.instrBudget.total.Add(delta)
	vm.instrCount = total
	vm.instrSynced = total
}

// errTerminated is what a terminated VM's interrupt poll reports. It reads like
// a context cancellation because that is what it is from the running chunk's
// point of view: the owner of this VM withdrew it.
var errTerminated = errors.New("execution interrupted: VM closed")

// Terminate asks this VM to stop executing Lua: the next interrupt poll
// (CheckInterrupt, reached at loop back-edges and at calls) unwinds the running
// chunk with an "execution interrupted" error, exactly as a cancelled context
// does. Unlike SetContext it is safe to call from another goroutine while the VM
// is running, and it is one-way — a terminated VM stays terminated.
//
// It exists for the coroutine implementation in package stdlib, where a
// coroutine runs on its own goroutine against state its VM family shares. The
// owner of such a goroutine has to be able to stop it before walking away, and
// the coroutine's context (inherited from the parent VM) is not necessarily
// cancellable: VM.Close uses Terminate to bound the <close> handlers of the
// abandoned coroutines it reaps, whatever context it was given.
func (vm *VM) Terminate() {
	vm.terminated.Store(true)
}

// Terminated reports whether Terminate has been called on this VM.
func (vm *VM) Terminated() bool {
	return vm.terminated.Load()
}

// Sentinel values for callFrame fields.
const (
	MultiReturn        = -1  // return all results
	UseVMTop           = -1  // callFrame.argc: compute arg count from vm.top
	VarargBufferOffset = 256 // stack gap between MaxStack and vararg storage
)

// Stack sizing parameters.
const (
	initialStackSize  = 64  // initial slot count of a fresh VM's value stack
	stackGrowChunk    = 256 // most slots appended each time the stack grows
	stackSafetyMargin = 10  // extra headroom reserved above a call's args for temporaries/metamethods
)

// initialCallDepth is the initial capacity of a fresh VM's call stack. Like
// initialStackSize it is sized for a coroutine, which rarely nests more than a
// few calls and may live only for one request; both grow by doubling.
const initialCallDepth = 4

// callFrame represents a function call on the call stack. One is written per
// call, so it is kept small: whatever the closure or the prototype already says
// (the function value, whether the function is vararg) is not repeated here.
type callFrame struct {
	closure   *Closure       // Lua function being executed; nil for a native frame
	native    *nativeFuncBox // native function being executed; nil for a Lua frame
	pc        int            // Program counter (next instruction to execute)
	base      int            // Base stack index for this frame's registers
	varargs   []Value        // Vararg values stored off-stack to prevent cross-frame overlap
	argc      int32          // Argument count for native functions (UseVMTop = use vm.top)
	ftransfer int32          // First "transfer" index for debug hooks (1-based, 0 = unavailable)
	ntransfer int32          // Number of transfer values for debug hooks

	isTailCall bool // True if this was a tail call
	callHint
}

// enterLua makes f the frame of a call to cl with its registers at base and no
// extra arguments. It assigns every field, because f may still hold a frame
// popped earlier; one by one, because a composite literal would be assembled
// elsewhere and copied.
func (f *callFrame) enterLua(cl *Closure, base int, hint *callHint) {
	f.closure = cl
	f.native = nil
	f.pc = 0
	f.base = base
	f.varargs = nil
	f.argc = UseVMTop // Lua frames use vm.top for ArgCount
	f.ftransfer = 1
	f.ntransfer = int32(cl.Proto.NumParams) // luaD_hookcall counts every parameter slot, nil-filled ones included
	f.isTailCall = false
	if *hint == (callHint{}) {
		f.callHint = callHint{}
	} else {
		f.callHint = *hint
		*hint = callHint{}
	}
}

// enterNative is enterLua for a native function called with argc arguments.
func (f *callFrame) enterNative(fn *nativeFuncBox, base, argc int, hint callHint) {
	f.closure = nil
	f.native = fn
	f.pc = 0
	f.base = base
	f.varargs = nil
	f.argc = int32(argc)
	f.ftransfer = 1 // args start at getlocal index 1 (base+1 = first arg)
	f.ntransfer = int32(argc)
	f.isTailCall = false
	f.callHint = hint
}

// pushFrame extends the call stack by one frame, whose contents the caller has
// to assign.
func (vm *VM) pushFrame() *callFrame {
	n := len(vm.callStack)
	if n < cap(vm.callStack) {
		vm.callStack = vm.callStack[:n+1]
	} else {
		vm.callStack = append(vm.callStack, callFrame{})
	}
	return &vm.callStack[n]
}

// callHint is what a call made by the VM itself, rather than by a call
// instruction, tells the frame it creates.
type callHint struct {
	callName              string      // Override name for debug.getinfo (e.g., "close" for __close)
	extraArgs             int32       // Number of extra arguments added by __call metamethod chains
	callNameWhat          frameOrigin // Where callName comes from
	suppressTracebackName bool
}

// frameOrigin says which part of the VM called a function that no call
// instruction names.
type frameOrigin uint8

const (
	originCall       frameOrigin = iota // an ordinary call
	originMetamethod                    // a metamethod event
	originHook                          // the debug hook
)

// String returns the origin as debug.getinfo's namewhat.
func (o frameOrigin) String() string {
	switch o {
	case originMetamethod:
		return nwMetamethod
	case originHook:
		return nwHook
	}
	return ""
}

// function returns the function the frame is running.
func (f *callFrame) function() Value {
	if f.closure != nil {
		return NewFunction(f.closure)
	}
	return Value{typ: typeNativeFunc, ptr: f.native}
}

// New creates a new VM with an empty global environment.
// Optional VMOption arguments can configure context and limits.
func New(opts ...VMOption) *VM {
	vm := &VM{
		stack:         make([]Value, initialStackSize),
		callStack:     make([]callFrame, 0, initialCallDepth),
		globals:       NewEmptyTable(),
		state:         &vmState{gcMode: "generational", gcRunning: true},
		instrBudget:   &instrBudget{},
		ctx:           context.Background(),
		gcQueue:       &gcQueue{},
		internalState: make(map[string]any),
		internalMu:    &sync.Mutex{},
	}
	for _, opt := range opts {
		opt(vm)
	}
	return vm
}

// Globals returns the global table.
func (vm *VM) Globals() LuaTable {
	return vm.globals
}

// SetGlobal sets a global variable.
// String keys are always valid, so this never returns an error.
func (vm *VM) SetGlobal(name string, value Value) {
	_ = vm.globals.Set(NewString(name), value) // string key cannot fail
}

// GetGlobal gets a global variable.
func (vm *VM) GetGlobal(name string) Value {
	return vm.globals.Get(NewString(name))
}

// Run executes a compiled prototype and returns the results. The prototype's
// first upvalue is automatically bound to the VM's global table (_ENV).
// Errors from the Lua program are caught and returned as Go errors.
func (vm *VM) Run(proto *compiler.Proto) ([]Value, error) {
	return vm.RunArgs(proto, nil)
}

// RunArgs is Run with arguments passed to the main chunk as varargs — the
// reference standalone interpreter hands script arguments to the chunk this
// way (available as `...` in addition to the global arg table).
func (vm *VM) RunArgs(proto *compiler.Proto, args []Value) ([]Value, error) {
	// Create main closure
	closure := NewClosure(proto)
	// The main chunk has _ENV as its first upvalue
	if len(proto.Upvalues) > 0 {
		// Create a closed upvalue containing globals
		closure.Upvalues[0] = &Upvalue{
			closed: NewTable(vm.globals),
			isOpen: false,
		}
	}

	return vm.ProtectedCall(NewFunction(closure), args)
}

// GetMsgHandler returns the current xpcall message handler.
func (vm *VM) GetMsgHandler() Value { return vm.msgHandler }

// SetMsgHandler sets the xpcall message handler.
func (vm *VM) SetMsgHandler(h Value) {
	vm.msgHandler = h
	vm.disarmedMsgHandler = Nil
}

// GetMsgHandlerResult returns the result from the last message handler call.
func (vm *VM) GetMsgHandlerResult() Value { return vm.msgHandlerResult }

// SetMsgHandlerResult sets the message handler result.
func (vm *VM) SetMsgHandlerResult(r Value) { vm.msgHandlerResult = r }

// IsMsgHandlerUsed returns whether the message handler was invoked.
func (vm *VM) IsMsgHandlerUsed() bool { return vm.msgHandlerUsed }

// SetMsgHandlerUsed sets whether the message handler was invoked.
func (vm *VM) SetMsgHandlerUsed(used bool) { vm.msgHandlerUsed = used }

// callMsgHandler calls the xpcall message handler with retry logic.
// In Lua 5.4, if the message handler itself errors, it is re-invoked with
// the new error value. This continues until the handler succeeds or a
// stack overflow / recursion limit is hit (producing "error in error handling").
// The errorCallStack parameter is the call stack snapshot at the error point;
// it is temporarily swapped in so debug.traceback works inside the handler.
func (vm *VM) callMsgHandler(msgh Value, errVal Value, errorCallStack []callFrame) {
	truncatedStack := vm.callStack

	// Save and increase max call depth for handler headroom
	savedHandlerDepth := vm.msgHandlerDepth
	defer func() {
		// Deferred so that an os.exit in the handler leaves the VM as it was.
		vm.msgHandlerDepth = savedHandlerDepth
		vm.callStack = truncatedStack
	}()
	if vm.limits.MaxCallDepth >= 0 {
		needed := vm.callDepthBase + len(errorCallStack) + 200
		if needed > max(vm.limits.MaxCallDepth, vm.msgHandlerDepth) {
			vm.msgHandlerDepth = needed
		}
	}

	// Track that we're inside a message handler so nested pcall can
	// detect stack overflow as "error in error handling".
	vm.inMsgHandler++
	defer func() { vm.inMsgHandler-- }()

	const maxRetries = 200

	// tryHandler invokes the message handler once with errv. It returns the
	// handler's results and whether it errored; on error, nextErr carries the
	// new error value to retry with.
	tryHandler := func(errv Value) (hResults []Value, errored bool, nextErr Value) {
		var hErr error
		var panicked bool
		nextErr = errv
		func() {
			defer func() {
				if hr := recover(); hr != nil {
					if vm.passesProtection(hr) {
						panic(hr)
					}
					panicked = true
					if le, ok := hr.(*LuaError); ok {
						nextErr = le.Value
					} else {
						msg := fmt.Sprintf("%v", hr)
						msg = vm.AddCallerLocation(msg)
						nextErr = NewString(msg)
					}
				}
			}()
			vm.callStack = errorCallStack
			exit := vm.EnterNonYieldable()
			defer exit()
			hResults, hErr = vm.protectedCall(msgh, []Value{errv})
		}()
		if panicked {
			return nil, true, nextErr
		}
		if hErr != nil {
			if le, ok := hErr.(*LuaError); ok {
				nextErr = le.Value
			} else {
				nextErr = NewString(hErr.Error())
			}
			return nil, true, nextErr
		}
		return hResults, false, errv
	}

	curErrVal := errVal
	succeeded := false

	for attempt := 0; attempt < maxRetries; attempt++ {
		hResults, errored, nextErr := tryHandler(curErrVal)
		if errored {
			// Handler errored; retry with the new error value.
			curErrVal = nextErr
			continue
		}
		// Handler succeeded.
		if len(hResults) > 0 {
			vm.msgHandlerResult = hResults[0]
		} else {
			vm.msgHandlerResult = Nil
		}
		succeeded = true
		break
	}

	if !succeeded {
		// The handler recursed past the C-call limit. Reference Lua raises
		// "C stack overflow" (luaE_checkcstack -> luaG_runerror) and then
		// invokes the handler ONE more time with that message via
		// luaG_errormsg. If the handler returns, that result is the final
		// message (e.g. a handler that passes non-number errors straight
		// through yields "C stack overflow"); if it errors again, the limit
		// is truly exhausted and the message becomes "error in error handling".
		hResults, errored, _ := tryHandler(NewString("C stack overflow"))
		if errored {
			vm.msgHandlerResult = NewString("error in error handling")
		} else if len(hResults) > 0 {
			vm.msgHandlerResult = hResults[0]
		} else {
			vm.msgHandlerResult = Nil
		}
	}

	vm.msgHandlerUsed = true
}

// ProtectedCall calls a function in protected mode, catching any Lua errors.
// If fn is a table with a __call metamethod, the metamethod is invoked.
// Returns the function's results on success, or an error on failure.
// This is the Go equivalent of Lua's pcall().
//
// Like lua_pcall with no message handler, the call is its own error
// boundary: a native function that makes it while a Lua xpcall is in
// progress does not run that xpcall's message handler on the errors it
// catches, and leaves the handler armed for the xpcall's own error.
func (vm *VM) ProtectedCall(fn Value, args []Value) ([]Value, error) {
	if !vm.msgHandler.IsNil() || !vm.disarmedMsgHandler.IsNil() {
		savedMsgHandler := vm.msgHandler
		savedDisarmed := vm.disarmedMsgHandler
		savedMsgHandlerUsed := vm.msgHandlerUsed
		savedMsgHandlerResult := vm.msgHandlerResult
		savedErrorCallStack := vm.lastErrorCallStack
		vm.msgHandler = Nil
		vm.disarmedMsgHandler = Nil
		vm.msgHandlerUsed = false
		vm.msgHandlerResult = Nil
		vm.lastErrorCallStack = nil
		defer func() {
			vm.msgHandler = savedMsgHandler
			vm.disarmedMsgHandler = savedDisarmed
			vm.msgHandlerUsed = savedMsgHandlerUsed
			vm.msgHandlerResult = savedMsgHandlerResult
			vm.lastErrorCallStack = savedErrorCallStack
		}()
	}
	results, err := vm.protectedCall(fn, args)
	// A Lua function's results come back in vm.retBuf, which the next call
	// into the VM overwrites and a collection clears. The caller owns what
	// it is handed, so give it a copy.
	if len(results) > 0 && &results[0] == &vm.retBuf[0] {
		results = append([]Value(nil), results...)
	}
	return results, err
}

// ProtectedCallDiscardTraceback is ProtectedCallRaw for a caller that, like
// pcall, throws away the call-stack snapshot of an error it catches (see
// [VM.ClearLastErrorCallStack]). Taking the snapshot costs time in proportion
// to the depth of the stack, so it is skipped where nothing could read it: no
// message handler is pending and no <close> handler has to run.
func (vm *VM) ProtectedCallDiscardTraceback(fn Value, args []Value) ([]Value, error) {
	vm.discardErrorStack = true
	return vm.protectedCall(fn, args)
}

// ProtectedCallRaw is ProtectedCall for library code that implements
// xpcall, or that stands in for an unprotected lua_call and re-raises or
// reports what it catches (require, dofile, load's reader). An error
// raised inside fn reaches the pending xpcall message handler at its raise
// point, as it would through lua_call, and IsMsgHandlerUsed and
// GetMsgHandlerResult report what the handler made of it. The results may
// share a buffer that the VM reuses on its next call, so they must be
// consumed before calling back into the VM.
func (vm *VM) ProtectedCallRaw(fn Value, args []Value) ([]Value, error) {
	return vm.protectedCall(fn, args)
}

func (vm *VM) protectedCall(fn Value, args []Value) (results []Value, err error) {
	// Save VM state for recovery
	savedTop := vm.top
	savedCallStackLen := len(vm.callStack)
	savedOpenUpvaluesLen := len(vm.openUpvalues)
	discardErrorStack := vm.discardErrorStack
	vm.discardErrorStack = false
	// Save and clear skipTBCCleanup: this call's recovery uses the saved
	// value, but nested ProtectedCalls (from pcall) see false so they
	// still close TBC vars normally.
	//
	// Caveat: this one flag conflates three concerns in the recovery path
	// below — running __close handlers, restoring vm.top, and closing open
	// upvalues. Callers that re-raise immediately (ProtectedCallCoroutine and
	// the ProtectedCallNoTBCClose sites) are fine, because the enclosing real
	// protected boundary repairs all three. A caller that swallowed the error
	// instead would leak an elevated vm.top and stale open upvalues; do not
	// add such a caller without splitting the flag first.
	skipTBC := vm.skipTBCCleanup
	vm.skipTBCCleanup = false
	// callFunction restores the caller's line-hook state only when the
	// callee returns; an error that unwinds past it leaves the callee's.
	savedHookLine := vm.lastHookLine
	savedHookPC := vm.lastHookPC

	// The outermost call leaves the VM idle until the host, if ever, calls it
	// again. Deferred first, to run after the recovery below.
	if savedCallStackLen == 0 {
		defer vm.ReleaseArgBuffer()
	}

	defer func() {
		if r := recover(); r != nil {
			if vm.passesProtection(r) {
				panic(r)
			}
			// Like rethook setting L->oldpc when pcall returns, give the
			// calling frame back its own line tracking, so the rest of the
			// line the pcall sits on is not reported as a new line.
			vm.lastHookLine = savedHookLine
			vm.lastHookPC = savedHookPC
			// Preserve LuaError so pcall/xpcall can return the original Lua value
			// locatedMsg stores the file:line-prefixed error for non-LuaError panics,
			// used later by the xpcall message handler.
			var locatedMsg string
			if le, ok := r.(*LuaError); ok {
				err = le
			} else if e, ok := r.(error); ok {
				// A Go error value is a runtime error (raised via runtimeError)
				// that was already positioned at raise time from the frame
				// current then — a native function's runtime error is bare,
				// matching Lua's luaG_runerror on a C frame. Adding the
				// caller's location here would wrongly prefix e.g. a C
				// iterator's "attempt to index a nil value" with the
				// for-loop's source:line.
				locatedMsg = e.Error()
				err = e
			} else {
				// A string panic is a luaL_error-style error from a stdlib
				// arg check; add the calling Lua frame's source:line: prefix
				// (like Lua 5.4's luaL_where(L,1) / luaG_addinfo).
				msg := fmt.Sprintf("%v", r)
				locatedMsg = vm.AddCallerLocation(msg)
				err = fmt.Errorf("%s", locatedMsg)
			}
			results = nil

			// When inside an xpcall message handler, a stack overflow
			// caught by a nested pcall becomes "error in error handling"
			// (matching Lua 5.4's LUA_ERRERR from luaE_checkcstack).
			if vm.inMsgHandler > 0 {
				if isStackOverflow(r) {
					err = fmt.Errorf("error in error handling")
					// Skip message handler logic — just restore state
					if len(vm.callStack) > savedCallStackLen {
						vm.callStack = vm.callStack[:savedCallStackLen]
					}
					if !skipTBC {
						vm.top = savedTop
						for i := len(vm.openUpvalues) - 1; i >= savedOpenUpvaluesLen; i-- {
							vm.openUpvalues[i].Close()
						}
						vm.openUpvalues = vm.openUpvalues[:savedOpenUpvaluesLen]
					}
					return
				}
			}

			// Save the full call stack snapshot before truncation so the
			// xpcall message handler can see the stack at the error point.
			var errorCallStack []callFrame
			// Only save if no inner ProtectedCall already captured a richer
			// snapshot (e.g. __tostring → error re-raised by luaToString).
			unread := discardErrorStack && !slices.ContainsFunc(vm.tbcVars,
				func(slot int) bool { return slot >= savedTop })
			if vm.msgHandler.IsNil() && vm.lastErrorCallStack == nil && !unread {
				vm.lastErrorCallStack = make([]callFrame, len(vm.callStack))
				copy(vm.lastErrorCallStack, vm.callStack)
			}
			if !vm.msgHandler.IsNil() && vm.lastErrorCallStack == nil {
				errorCallStack = make([]callFrame, len(vm.callStack))
				copy(errorCallStack, vm.callStack)
			}

			// Restore call stack (but NOT vm.top yet — __close handlers need
			// the stack pointer past the TBC variables to avoid overwriting them)
			if len(vm.callStack) > savedCallStackLen {
				vm.callStack = vm.callStack[:savedCallStackLen]
			}

			// In Lua 5.4, the xpcall message handler runs BEFORE TBC variables
			// are closed, so it can inspect pre-cleanup state. If a __close
			// handler then errors, the message handler is called AGAIN with
			// the __close error, and that result replaces the original.
			var msgh Value
			if vm.msgHandler.IsNil() && !vm.disarmedMsgHandler.IsNil() {
				// Handled at an inner boundary, which re-raised the error.
				msgh = vm.disarmedMsgHandler
				vm.disarmedMsgHandler = Nil
			} else if errorCallStack != nil {
				// Call message handler with original error first
				msgh = vm.msgHandler
				vm.msgHandler = Nil
				var errVal Value
				if le, ok := r.(*LuaError); ok {
					errVal = le.Value
				} else {
					errVal = NewString(locatedMsg)
				}
				vm.callMsgHandler(msgh, errVal, errorCallStack)
			} else if !vm.msgHandler.IsNil() && vm.lastErrorCallStack != nil {
				// callCloseHandlers from a prior level saved a __close error stack
				msgh = vm.msgHandler
				vm.msgHandler = Nil
				var errVal Value
				if le, ok := r.(*LuaError); ok {
					errVal = le.Value
				} else {
					errVal = NewString(locatedMsg)
				}
				closeErrStack := vm.lastErrorCallStack
				vm.lastErrorCallStack = nil
				vm.callMsgHandler(msgh, errVal, closeErrStack)
			}

			// Close TBC variables AFTER the message handler has run.
			if !skipTBC {
				// Extract the Lua error value to pass to __close handlers
				var closeErrVal Value
				if !msgh.IsNil() {
					closeErrVal = vm.msgHandlerResult
				} else if le, ok := r.(*LuaError); ok {
					closeErrVal = le.Value
				} else {
					closeErrVal = NewString(locatedMsg)
				}
				if !msgh.IsNil() {
					vm.msgHandler = msgh
				}
				// Close the variables declared in frames at or above savedTop.
				// If a handler errors, its error replaces err but the other
				// handlers still run.
				closeErr := vm.closeHandlersProtected(savedTop, closeErrVal, true, !msgh.IsNil())
				vm.msgHandler = Nil

				if closeErr != nil {
					if !msgh.IsNil() {
						err = &LuaError{Value: vm.msgHandlerResult}
					} else {
						err = panicError(closeErr)
					}
				}
			}
			vm.disarmedMsgHandler = msgh
			// Restore vm.top after __close handlers are done.
			// When skipTBC is set (coroutine top-level), keep the stack
			// intact so ClosePendingTBC can access TBC values later.
			if !skipTBC {
				vm.top = savedTop
			}
			// Close upvalues (but not when skipTBC, since TBC vars may reference them)
			if !skipTBC {
				for i := len(vm.openUpvalues) - 1; i >= savedOpenUpvaluesLen; i-- {
					vm.openUpvalues[i].Close()
				}
				vm.openUpvalues = vm.openUpvalues[:savedOpenUpvaluesLen]
			}

		}
	}()

	if fn.IsNativeFunc() {
		// For native functions, we need to set up a temp frame
		nf := fn.AsNativeFunc()
		base := vm.top
		vm.ensureStack(base + len(args) + stackSafetyMargin)

		// Copy arguments (slot 0 is reserved for the function, args start at 1)
		vm.stack[base] = fn
		for i, arg := range args {
			vm.stack[base+1+i] = arg
		}

		// Clear any slots beyond the arguments to prevent stale data from affecting
		// optional argument checks (e.g., if !v.Get(5).IsNil())
		clearStart := base + 1 + len(args)
		clearEnd := clearStart + 4
		if clearEnd > len(vm.stack) {
			clearEnd = len(vm.stack)
		}
		for i := clearStart; i < clearEnd; i++ {
			vm.stack[i] = Nil
		}

		// Push a call frame so Get/Set/ArgCount work correctly
		// argc stored so ArgCount doesn't depend on vm.top
		vm.callStack = append(vm.callStack, callFrame{
			base:      base,
			argc:      int32(len(args)),
			native:    fn.ptr.(*nativeFuncBox),
			ftransfer: 1,
			ntransfer: int32(len(args)),
			callHint:  callHint{suppressTracebackName: vm.pending.suppressTracebackName},
		})
		vm.pending.suppressTracebackName = false
		noHooks := vm.pendingNoHooks
		vm.pendingNoHooks = false

		// Advance vm.top past the arguments so that any metamethod
		// calls from within the native function (e.g. __lt in math.max)
		// allocate their frames AFTER these args, not overlapping them.
		vm.top = base + 1 + len(args)

		// Fire call hook after frame is pushed (matching doCall behavior)
		if !noHooks {
			vm.fireCallHook()
		}
		args = vm.nativeHookArgs(base, args)

		// Call native function
		nResults := nf(vm)

		// Collect results
		results = make([]Value, nResults)
		for i := 0; i < nResults; i++ {
			results[i] = vm.stack[base+i]
		}

		// Fire return hook before popping the frame
		if !noHooks {
			vm.fireNativeReturnHook(args, results)
		}

		// Pop the call frame
		vm.callStack = vm.callStack[:len(vm.callStack)-1]

		vm.top = savedTop
		return results, nil
	}

	if fn.IsFunction() {
		results, err = vm.call(fn.AsClosure(), args)
		return results, err
	}

	// Resolve __call metamethod chain (up to MaxCallChainDepth levels).
	// Each level adds one extra argument, reported as getinfo's extraargs.
	// The handler is called from Go (from a C function, in reference), so
	// it gets no call-site name.
	cur := fn
	extraArgs := 0
	for depth := 1; ; depth++ {
		mm := vm.getMetafield(cur, MetaCall)
		if mm.IsNil() {
			// Report the type of the value that actually failed to be callable
			// (the current link in the __call chain), not the original object.
			// This matches reference Lua and the OP_CALL dispatch path.
			return nil, vm.runtimeError("attempt to call a %s value", vm.ObjTypeName(cur))
		}
		if depth > MaxCallChainDepth {
			return nil, vm.runtimeError("'__call' chain too long")
		}
		// Prepend cur as self
		newArgs := make([]Value, len(args)+1)
		newArgs[0] = cur
		copy(newArgs[1:], args)
		args = newArgs
		extraArgs = depth

		if mm.IsNativeFunc() || mm.IsFunction() {
			fn = mm
			break
		}
		// mm is itself not directly callable; continue resolving
		cur = mm
	}

	// Dispatch the resolved function
	if fn.IsNativeFunc() {
		nf := fn.AsNativeFunc()
		base := vm.top
		vm.ensureStack(base + len(args) + stackSafetyMargin)

		vm.stack[base] = fn
		for i, arg := range args {
			vm.stack[base+1+i] = arg
		}

		clearStart := base + 1 + len(args)
		clearEnd := clearStart + 4
		if clearEnd > len(vm.stack) {
			clearEnd = len(vm.stack)
		}
		for i := clearStart; i < clearEnd; i++ {
			vm.stack[i] = Nil
		}

		vm.callStack = append(vm.callStack, callFrame{
			base:      base,
			argc:      int32(len(args)),
			native:    fn.ptr.(*nativeFuncBox),
			ftransfer: 1,
			ntransfer: int32(len(args)),
			callHint:  callHint{extraArgs: int32(extraArgs), suppressTracebackName: vm.pending.suppressTracebackName},
		})
		vm.pending.suppressTracebackName = false
		vm.top = base + 1 + len(args)
		vm.fireCallHook()
		args = vm.nativeHookArgs(base, args)

		nResults := nf(vm)
		results = make([]Value, nResults)
		for i := 0; i < nResults; i++ {
			results[i] = vm.stack[base+i]
		}

		vm.fireNativeReturnHook(args, results)
		vm.callStack = vm.callStack[:len(vm.callStack)-1]

		vm.top = savedTop
		return results, nil
	}

	// fn.IsFunction()
	vm.pending.extraArgs = int32(extraArgs)
	results, err = vm.call(fn.AsClosure(), args)
	return results, err
}

// callUnprotected calls a function without catching errors, so panics
// (Lua errors) propagate to the enclosing pcall/xpcall. Used by hook dispatch
// to match Lua 5.4 semantics where hook errors are not silently swallowed.
func (vm *VM) callUnprotected(fn Value, args []Value) {
	if fn.IsNativeFunc() {
		nf := fn.AsNativeFunc()
		savedTop := vm.top
		base := vm.top
		vm.ensureStack(base + len(args) + stackSafetyMargin)
		vm.stack[base] = fn

		for i, arg := range args {
			vm.stack[base+1+i] = arg
		}
		clearStart := base + 1 + len(args)
		clearEnd := clearStart + 4
		if clearEnd > len(vm.stack) {
			clearEnd = len(vm.stack)
		}
		for i := clearStart; i < clearEnd; i++ {
			vm.stack[i] = Nil
		}

		vm.callStack = append(vm.callStack, callFrame{
			base:   base,
			argc:   int32(len(args)),
			native: fn.ptr.(*nativeFuncBox),
		})
		// Advance vm.top past args so metamethod frames don't overlap.
		vm.top = base + 1 + len(args)
		nf(vm)
		vm.callStack = vm.callStack[:len(vm.callStack)-1]
		vm.top = savedTop
		return
	}

	if fn.IsFunction() {
		vm.call(fn.AsClosure(), args) //nolint:errcheck
		return
	}

	// Resolve __call metamethod chain (up to MaxCallChainDepth levels)
	origFn := fn
	cur := fn
	extraArgs := 0
	for depth := 1; ; depth++ {
		mm := vm.getMetafield(cur, MetaCall)
		if mm.IsNil() {
			panic(vm.runtimeError("attempt to call a %s value", vm.ObjTypeName(origFn)))
		}
		if depth > MaxCallChainDepth {
			panic(vm.runtimeError("'__call' chain too long"))
		}
		// Prepend cur as self
		newArgs := make([]Value, len(args)+1)
		newArgs[0] = cur
		copy(newArgs[1:], args)
		args = newArgs
		extraArgs = depth

		if mm.IsNativeFunc() || mm.IsFunction() {
			fn = mm
			break
		}
		cur = mm
	}

	// Dispatch the resolved function
	if fn.IsNativeFunc() {
		nf := fn.AsNativeFunc()
		savedTop := vm.top
		base := vm.top
		vm.ensureStack(base + len(args) + stackSafetyMargin)
		vm.stack[base] = fn
		for i, arg := range args {
			vm.stack[base+1+i] = arg
		}
		clearStart := base + 1 + len(args)
		clearEnd := clearStart + 4
		if clearEnd > len(vm.stack) {
			clearEnd = len(vm.stack)
		}
		for i := clearStart; i < clearEnd; i++ {
			vm.stack[i] = Nil
		}
		vm.callStack = append(vm.callStack, callFrame{
			base:     base,
			argc:     int32(len(args)),
			native:   fn.ptr.(*nativeFuncBox),
			callHint: callHint{extraArgs: int32(extraArgs)},
		})
		vm.top = base + 1 + len(args)
		nf(vm)
		vm.callStack = vm.callStack[:len(vm.callStack)-1]
		vm.top = savedTop
		return
	}

	vm.pending.extraArgs = int32(extraArgs)
	vm.call(fn.AsClosure(), args) //nolint:errcheck
}

// NewCoroutineVM creates a new VM for running a coroutine. The child VM shares
// the parent's globals, string metatable, providers, limits, and output buffer,
// but has its own stack, call stack, and upvalue tracking. Communication between
// parent and child happens through the yieldCh and resumeCh channels.
func NewCoroutineVM(parent *VM, yieldCh, resumeCh chan []Value, coID int) *VM {
	co := &VM{
		stack:           make([]Value, initialStackSize),
		callStack:       make([]callFrame, 0, initialCallDepth),
		globals:         parent.globals,
		state:           parent.state,
		yieldCh:         yieldCh,
		resumeCh:        resumeCh,
		coroutineID:     coID,
		codeProvider:    parent.codeProvider,
		vmID:            parent.vmID,
		chunkName:       parent.chunkName,
		ioProvider:      parent.ioProvider,
		osProvider:      parent.osProvider,
		execProvider:    parent.execProvider,
		exitHandler:     parent.exitHandler,
		debugProvider:   parent.debugProvider,
		chanProvider:    parent.chanProvider,
		timeProvider:    parent.timeProvider,
		processProvider: parent.processProvider,
		loadLibProvider: parent.loadLibProvider,
		printProvider:   parent.printProvider,
		instrBudget:     parent.instrBudget,
		callDepthBase:   parent.callDepthBase + len(parent.callStack),
		captureOutput:   parent.captureOutput,
		outputLines:     parent.outputLines,
		gcQueue:         parent.gcQueue,
		internalState:   parent.internalState,
		internalMu:      parent.internalMu,
	}
	co.InheritControls(parent)
	// Termination is one-way and covers everything the terminated VM goes on to
	// create: a <close> handler that is told to unwind must not leave a coroutine
	// behind that is still free to run.
	if parent.terminated.Load() {
		co.terminated.Store(true)
	}
	return co
}

// InheritControls makes a coroutine's VM run under the current context and
// limits of from, the VM that is about to run it. NewCoroutineVM does this when
// the coroutine is created; a coroutine implementation must repeat it whenever
// it hands control to the coroutine, because either VM may be reused under a
// different context or limits in between. Any context or limits set directly on
// the coroutine's VM are replaced.
//
// It also hands over the instruction budget the two VMs share: what from has
// executed so far is published, and vm adopts the family's total. Otherwise a
// count left over from before a ResetInstructionCount would be held against the
// limit inherited now.
//
// Termination is not among them, since it cannot be taken back: a coroutine
// inherits it at creation only. A coroutine implementation that wants a
// terminated VM to stop older coroutines it goes on to run has to Terminate them.
//
// The call depth is counted from where from stands now, if that is shallower
// than where the coroutine was created. A from that is running a message handler
// above the configured limit, as after a stack overflow, lends the coroutine its
// raised limit until control is handed over again; without it the coroutine
// would be over the limit before its first call.
//
// The depth of nested __close passes (see EnterCloseChain) is from's as well, so
// that it bounds recursion through coroutines without counting those that are
// merely suspended inside a handler.
//
// Call it only while no goroutine is running vm, from the goroutine that owns
// from, and with a happens-before edge to the goroutine that will run vm.
func (vm *VM) InheritControls(from *VM) {
	from.SyncInstructionBudget()
	vm.setContext(from.ctx)
	vm.setLimits(from.limits)
	vm.SyncInstructionBudget()
	vm.callDepthBase = min(vm.callDepthBase, from.callDepthBase+len(from.callStack))
	vm.closeBase = from.closeBase + from.closeDepth
	vm.msgHandlerDepth = 0
	if limit := vm.maxCallDepth(); limit > 0 && from.msgHandlerDepth > limit {
		vm.msgHandlerDepth = from.msgHandlerDepth
	}
}

// CoroutineState returns the value stored by SetCoroutineState, or nil.
func (vm *VM) CoroutineState() any {
	return vm.coState
}

// SetCoroutineState attaches the coroutine implementation's own record of the
// coroutine to its VM, so that it can be found from the thread object and lives
// exactly as long. Package stdlib uses it; set it before the coroutine starts.
func (vm *VM) SetCoroutineState(state any) {
	vm.coState = state
}

// SetStringMeta sets the metatable for all strings.
func (vm *VM) SetStringMeta(mt LuaTable) {
	vm.state.stringMeta = mt
}

// StringMeta returns the string metatable.
func (vm *VM) StringMeta() LuaTable {
	return vm.state.stringMeta
}

// SetNumberMeta sets the metatable for all numbers.
func (vm *VM) SetNumberMeta(mt LuaTable) {
	vm.state.numberMeta = mt
}

// NumberMeta returns the number metatable.
func (vm *VM) NumberMeta() LuaTable {
	return vm.state.numberMeta
}

// SetBoolMeta sets the metatable for all booleans.
func (vm *VM) SetBoolMeta(mt LuaTable) {
	vm.state.boolMeta = mt
}

// BoolMeta returns the boolean metatable.
func (vm *VM) BoolMeta() LuaTable {
	return vm.state.boolMeta
}

// SetNilMeta sets the metatable for nil values.
func (vm *VM) SetNilMeta(mt LuaTable) {
	vm.state.nilMeta = mt
}

// NilMeta returns the nil metatable.
func (vm *VM) NilMeta() LuaTable {
	return vm.state.nilMeta
}

// SetFunctionMeta sets the metatable for all functions.
func (vm *VM) SetFunctionMeta(mt LuaTable) {
	vm.state.functionMeta = mt
}

// FunctionMeta returns the function metatable.
func (vm *VM) FunctionMeta() LuaTable {
	return vm.state.functionMeta
}

// GetTypeMeta returns the type metatable for a value.
// Returns nil for tables (use table's own metatable) and types without metatables set.
func (vm *VM) GetTypeMeta(v Value) LuaTable {
	if v.IsString() {
		return vm.state.stringMeta
	}
	if v.IsNumber() {
		return vm.state.numberMeta
	}
	if v.IsBool() {
		return vm.state.boolMeta
	}
	if v.IsNil() {
		return vm.state.nilMeta
	}
	if v.IsFunction() || v.IsNativeFunc() {
		return vm.state.functionMeta
	}
	if v.IsLightUserdata() {
		return vm.state.lightUserdataMeta
	}
	if v.IsTable() {
		if tbl, ok := v.ptr.(*Table); ok && tbl.IsThread() {
			return vm.state.threadMeta
		}
	}
	return nil
}

// SetTypeMeta sets the type metatable for the given value's type.
func (vm *VM) SetTypeMeta(v Value, mt LuaTable) {
	if v.IsTable() {
		if tbl, ok := v.ptr.(*Table); ok && tbl.IsThread() {
			vm.state.threadMeta = mt
			return
		}
		v.AsTable().SetMetatable(mt)
		return
	}
	if v.IsString() {
		vm.state.stringMeta = mt
	} else if v.IsNumber() {
		vm.state.numberMeta = mt
	} else if v.IsBool() {
		vm.state.boolMeta = mt
	} else if v.IsNil() {
		vm.state.nilMeta = mt
	} else if v.IsFunction() || v.IsNativeFunc() {
		vm.state.functionMeta = mt
	} else if v.IsLightUserdata() {
		vm.state.lightUserdataMeta = mt
	}
}

// CoroutineID returns the coroutine ID for this VM (0 if main).
func (vm *VM) CoroutineID() int {
	return vm.coroutineID
}

// EnterClosingCoroutine declares that the next CloseAllTBC runs on behalf of
// coroutine.close. Once that pass is over, a __close error it raises
// propagates through the pcall/xpcall boundaries the coroutine was suspended
// in, all the way to coroutine.close. Protected calls made by the __close
// handlers themselves still catch their own errors.
func (vm *VM) EnterClosingCoroutine() {
	vm.closingCoroutine = true
}

// CallCoroutine calls a closure as a coroutine, with yield support.
// Uses ProtectedCall to ensure TBC variables are closed on error.
func (vm *VM) CallCoroutine(closure *Closure, args []Value) ([]Value, error) {
	return vm.ProtectedCallCoroutine(NewFunction(closure), args)
}

// ProtectedCallCoroutine is like ProtectedCall but skips TBC cleanup on error.
// Lua 5.4: TBC vars in a coroutine are NOT closed when it dies from
// an unhandled error (only closed on GC or coroutine.close).
func (vm *VM) ProtectedCallCoroutine(fn Value, args []Value) ([]Value, error) {
	vm.skipTBCCleanup = true
	return vm.protectedCall(fn, args)
}

// ProtectedCallNoTBCClose is ProtectedCall without acting as a to-be-closed
// boundary. Library code that calls back into Lua and unconditionally
// re-raises the returned error (gsub replacement functions, sort
// comparators, __tostring/__pairs dispatch) is an *unprotected* lua_call in
// reference Lua: pending <close> variables from the callback must survive
// until the enclosing real protected boundary (pcall/xpcall/host) — or stay
// pending for coroutine.close when the error escapes the coroutine.
func (vm *VM) ProtectedCallNoTBCClose(fn Value, args []Value) ([]Value, error) {
	vm.skipTBCCleanup = true
	return vm.protectedCall(fn, args)
}

// ClosePendingTBC closes all pending to-be-closed variables on this VM.
// Used by coroutine.close and wrap error recovery. Returns the final error
// value (which may be from a __close handler if one errors).
func (vm *VM) ClosePendingTBC(errVal Value, hasError bool) (finalErr error) {
	if len(vm.tbcVars) == 0 {
		return nil
	}
	// The handlers run on the *resumer's* goroutine against the dead
	// coroutine's VM, so the coroutine's yield/resume channels are still
	// installed but nobody is servicing them: closeDetachedTBC keeps a
	// coroutine.yield() in a handler from parking that goroutine forever.
	if vm.EnterCloseChain() {
		vm.ExitCloseChain()
		vm.tbcVars = vm.tbcVars[:0]
		return &LuaError{Value: NewString("C stack overflow")}
	}
	defer vm.ExitCloseChain()
	defer vm.ReleaseArgBuffer()
	if r := vm.closeDetachedTBC(errVal, hasError, true); r != nil {
		return panicError(r)
	}
	return nil
}

// ClearCallStack empties the call stack so debug.getinfo level queries return
// nil, while keeping the VM itself alive for hook queries and isyieldable.
func (vm *VM) ClearCallStack() {
	vm.callStack = vm.callStack[:0]
	vm.lastErrorCallStack = nil
	vm.top = 0
}

// ReleaseDeadStack nils out the value slots of a finished coroutine VM's stack
// so locals from its completed frames become collectable by Go's GC. Reference
// Lua frees a dead coroutine's stack while keeping the thread object alive; here
// the return values have already been copied out (co.result), so the entire
// live region can be cleared. callStack/top are left as-is (frames were already
// popped on normal return).
func (vm *VM) ReleaseDeadStack() {
	clear(vm.stack)
	clear(vm.retBuf[:])
	vm.top = 0
}

// ThreadObj returns the thread object representing this VM (for coroutine.running).
func (vm *VM) ThreadObj() Value {
	return vm.threadObj
}

// SetThreadObj sets the thread object representing this VM.
func (vm *VM) SetThreadObj(v Value) {
	vm.threadObj = v
}

// isStackOverflow checks whether a recovered panic value is a stack overflow error.
func isStackOverflow(r interface{}) bool {
	if le, ok := r.(*LuaError); ok {
		if le.Value.IsString() {
			s := le.Value.AsString()
			return strings.Contains(s, "stack overflow")
		}
	}
	if s, ok := r.(string); ok {
		return strings.Contains(s, "stack overflow")
	}
	return false
}

// GetCoroutineChannels returns the yield and resume channels if this VM is a coroutine.
func (vm *VM) GetCoroutineChannels() (yieldCh, resumeCh chan []Value) {
	return vm.yieldCh, vm.resumeCh
}

// maxCallDepth returns the effective call depth limit.
// Positive: use that value. Zero: use DefaultMaxCallDepth. Negative: unlimited.
func (vm *VM) maxCallDepth() int {
	if vm.msgHandlerDepth > 0 {
		return vm.msgHandlerDepth
	}
	if vm.limits.MaxCallDepth > 0 {
		return vm.limits.MaxCallDepth
	}
	if vm.limits.MaxCallDepth < 0 {
		return 0 // unlimited
	}
	return DefaultMaxCallDepth
}

// checkCallDepth panics with "stack overflow" if the effective call depth
// (callDepthBase + current callStack length) exceeds the limit. The panic
// is a *LuaError so pcall/xpcall can catch it. When the overflow occurs
// inside a metamethod or native function call chain, the message is
// "C stack overflow" to match Lua 5.4's behavior.
func (vm *VM) checkCallDepth() {
	max := vm.maxCallDepth()
	if max > 0 && vm.callDepthBase+len(vm.callStack) > max {
		msg := "stack overflow"
		if vm.hasCFrame() {
			msg = "C stack overflow"
		}
		panic(&LuaError{Value: NewString(vm.runtimeError("%s", msg).Error())})
	}
}

// hasCFrame reports whether the current overflow involves native (C) function
// frames in the recent call chain, used to decide between "stack overflow"
// and "C stack overflow".
func (vm *VM) hasCFrame() bool {
	if vm.metaCallDepth > 0 {
		return true
	}
	// A coroutine VM inherits call depth from its parent through a native frame
	// (e.g. coroutine.resume). Distinguish two overflow shapes:
	//   - Deep pure-Lua recursion inside a single coroutine: this VM's own
	//     callStack reaches the limit on its own. That is a Lua-stack
	//     "stack overflow".
	//   - Resume-within-resume nesting: each coroutine VM has only a shallow
	//     callStack but callDepthBase accumulates across many native resume
	//     frames. The inherited base dominates the overflow → "C stack overflow".
	// Treat the overflow as C-driven only when the inherited base (native
	// re-entrancy) — not this VM's own Lua frames — is what crosses the limit.
	if vm.callDepthBase > 0 {
		max := vm.maxCallDepth()
		if max > 0 && len(vm.callStack) <= max/2 {
			return true
		}
	}
	n := len(vm.callStack)
	limit := 10
	if limit > n {
		limit = n
	}
	for i := n - 1; i >= n-limit; i-- {
		if vm.callStack[i].closure == nil {
			return true
		}
	}
	return false
}

// EnterCloseChain enters one more level of nested __close passes and returns
// true if the depth now exceeds the call-depth limit (i.e. "C stack overflow").
// The depth is that of the VMs being executed: this one, the one that resumed
// or closes it, and so on, like the C-call count lua_resume takes from the
// resuming thread. The caller must call ExitCloseChain on the same VM when done
// regardless of the return value.
func (vm *VM) EnterCloseChain() bool {
	vm.closeDepth++
	// A chain of coroutine.close calls (each __close handler closing the
	// previous coroutine) consumes one C-stack frame per level in reference
	// Lua, which overflows at LUAI_MAXCCALLS (~200) rather than at the much
	// deeper Lua call-depth limit. Cap the close-chain at the C-call limit so
	// that deeply nested coroutine.close reports "C stack overflow" with a
	// reference-comparable depth, while still respecting a smaller per-VM
	// MaxCallDepth when one is configured.
	max := vm.maxCallDepth()
	if max <= 0 || max > maxCCalls {
		max = maxCCalls
	}
	return vm.closeBase+vm.closeDepth > max
}

// ExitCloseChain leaves a level entered with EnterCloseChain.
func (vm *VM) ExitCloseChain() {
	vm.closeDepth--
}

// metaArgsInline bounds the argument buffer that the callMetamethod* wrappers
// build on the Go stack. No metamethod takes more than three arguments
// (__newindex passes table, key and value), so the heap fallback in
// callMetamethodArgs never fires for the metamethods Lua itself dispatches.
const metaArgsInline = 4

// callMetamethod calls a metamethod with 2 arguments and returns the first result.
// name is the metamethod name without "__" prefix (e.g. "index", "add").
func (vm *VM) callMetamethod(name string, fn, arg1, arg2 Value) (Value, error) {
	var buf [metaArgsInline]Value
	buf[0], buf[1] = arg1, arg2
	return vm.callMetamethodN(name, fn, buf[:2])
}

// callMetamethod3 calls a metamethod with 3 arguments.
// name is the metamethod name without "__" prefix (e.g. "newindex").
func (vm *VM) callMetamethod3(name string, fn, arg1, arg2, arg3 Value) (Value, error) {
	var buf [metaArgsInline]Value
	buf[0], buf[1], buf[2] = arg1, arg2, arg3
	return vm.callMetamethodN(name, fn, buf[:3])
}

// callMetamethodArgs invokes a metamethod with an explicit argument list
// (arg1 plus zero or more extra arguments). Most metamethods take exactly two
// arguments (callMetamethod), but __close passes only the object on a normal
// close and (object, errobj) on an error close (see Lua 5.5 lfunc.c
// callclosemethod, which omits the error argument when there is no error).
func (vm *VM) callMetamethodArgs(name string, fn, arg1 Value, extra ...Value) (Value, error) {
	nargs := 1 + len(extra)
	if nargs <= metaArgsInline {
		var buf [metaArgsInline]Value
		buf[0] = arg1
		copy(buf[1:], extra)
		return vm.callMetamethodN(name, fn, buf[:nargs])
	}
	args := make([]Value, 0, nargs)
	args = append(args, arg1)
	args = append(args, extra...)
	return vm.callMetamethodN(name, fn, args)
}

// callMetamethodN is the shared body behind the callMetamethod* wrappers. It
// never retains args: the closure path copies them onto the VM stack, the
// native path writes them into the native frame, and callValue rebuilds the
// list to prepend self. That lets the wrappers pass a Go-stack buffer and keeps
// metamethod dispatch allocation-free.
func (vm *VM) callMetamethodN(name string, fn Value, args []Value) (Value, error) {
	vm.metaCallDepth++
	defer func() { vm.metaCallDepth-- }()

	if fn.IsFunction() {
		vm.pending.callName = name
		vm.pending.callNameWhat = originMetamethod
		// Some __close contexts should retain getinfo() naming but suppress the
		// synthetic "in metamethod 'close'" label in traceback output.
		results, err := vm.call(fn.AsClosure(), args)
		if err != nil {
			return Nil, err
		}
		if len(results) > 0 {
			return results[0], nil
		}
		return Nil, nil
	}

	if fn.IsNativeFunc() {
		// Save state
		savedTop := vm.top

		// Set up for native call at top of stack
		nativeBase := vm.top
		nargs := len(args)
		vm.ensureStack(nativeBase + nargs + stackSafetyMargin)
		for i, a := range args {
			vm.stack[nativeBase+1+i] = a
		}

		nativeFrame := callFrame{
			base:     nativeBase,
			argc:     int32(nargs),
			native:   fn.ptr.(*nativeFuncBox),
			callHint: callHint{callName: name, callNameWhat: originMetamethod, suppressTracebackName: vm.pending.suppressTracebackName},
		}
		vm.pending.suppressTracebackName = false
		vm.callStack = append(vm.callStack, nativeFrame)
		vm.top = nativeBase + 1 + nargs

		nRes := fn.AsNativeFunc()(vm)
		var result Value
		if nRes > 0 {
			result = vm.stack[nativeBase]
		} else {
			result = Nil
		}

		// Restore state
		vm.callStack = vm.callStack[:len(vm.callStack)-1]
		vm.top = savedTop

		return result, nil
	}

	// Not a direct function — try __call metamethod chain (callable tables, etc.)
	result, err := vm.callValue(name, fn, args)
	if err != nil {
		return Nil, err
	}
	return result, nil
}

// callValue calls a value that may be a callable table (table with __call metamethod).
// It resolves the __call chain and invokes the final function. If the value is not
// callable at all, it returns an error with the metamethod name context.
// name is the metamethod name without "__" prefix (used for error messages and debug info).
func (vm *VM) callValue(name string, fn Value, args []Value) (Value, error) {
	// Resolve __call chain: each level prepends self
	cur := fn
	for depth := 1; ; depth++ {
		mm := vm.getMetafield(cur, MetaCall)
		if mm.IsNil() {
			return Nil, vm.runtimeError("attempt to call a %s value (metamethod '%s')", vm.ObjTypeName(fn), name)
		}
		if depth > MaxCallChainDepth {
			return Nil, vm.runtimeError("'__call' chain too long")
		}
		// Prepend cur as self
		newArgs := make([]Value, len(args)+1)
		newArgs[0] = cur
		copy(newArgs[1:], args)
		args = newArgs

		if mm.IsFunction() {
			vm.pending.callName = name
			vm.pending.callNameWhat = originMetamethod
			vm.pending.extraArgs = int32(depth)
			results, err := vm.call(mm.AsClosure(), args)
			if err != nil {
				return Nil, err
			}
			if len(results) > 0 {
				return results[0], nil
			}
			return Nil, nil
		}

		if mm.IsNativeFunc() {
			savedTop := vm.top
			nativeBase := vm.top
			vm.ensureStack(nativeBase + len(args) + stackSafetyMargin)
			for i, a := range args {
				vm.stack[nativeBase+1+i] = a
			}
			nativeFrame := callFrame{
				base:     nativeBase,
				argc:     int32(len(args)),
				native:   mm.ptr.(*nativeFuncBox),
				callHint: callHint{extraArgs: int32(depth), callName: name, callNameWhat: originMetamethod},
			}
			vm.callStack = append(vm.callStack, nativeFrame)
			vm.top = nativeBase + 1 + len(args)

			nResults := mm.AsNativeFunc()(vm)
			var result Value
			if nResults > 0 {
				result = vm.stack[nativeBase]
			} else {
				result = Nil
			}

			vm.callStack = vm.callStack[:len(vm.callStack)-1]
			vm.top = savedTop
			return result, nil
		}

		// __call is itself not directly callable — continue resolving
		cur = mm
	}
}

// GetMetafield retrieves a metafield from a value's metatable (exported for stdlib use).
func (vm *VM) GetMetafield(v Value, key string) Value {
	return vm.getMetafield(v, key)
}

// getMetafield retrieves a metafield from a value's metatable
func (vm *VM) getMetafield(v Value, key string) Value {
	var mt LuaTable
	if v.IsTable() {
		if tbl, ok := v.ptr.(*Table); ok && tbl.IsThread() {
			mt = vm.state.threadMeta
		} else {
			mt = v.AsTable().Metatable()
		}
	} else if ud := v.AsUserdata(); ud != nil {
		mt = ud.Metatable()
	} else {
		mt = vm.GetTypeMeta(v)
	}
	if mt == nil {
		return Nil
	}
	// Fast path: concrete *Table avoids NewString allocation
	if ct, ok := mt.(*Table); ok {
		return ct.GetString(key)
	}
	return mt.Get(NewString(key))
}

// GetSourceLocation returns "source:line" for the given call stack level.
// Level 1 = the caller of the current function, level 2 = its caller, etc.
// Returns "" if the level is out of range or the frame at that level is native.
func (vm *VM) GetSourceLocation(level int) string {
	// callStack: len-1 is the current native frame (error()), we start from len-2.
	// Count all frames (native and Lua) to match Lua 5.4 level semantics.
	// If the frame at the target level is native (no Lua source), return "".
	idx := len(vm.callStack) - 2 // skip error() itself
	count := 0
	for idx >= 0 {
		count++
		if count == level {
			frame := vm.callStack[idx]
			if frame.closure == nil {
				return "" // native frame has no source
			}
			proto := frame.closure.Proto
			pc := frame.pc - 1
			if pc < 0 {
				pc = 0
			}
			if pc < len(proto.Lines) {
				return fmt.Sprintf("%s:%d", shortSrc(proto.Source), proto.Lines[pc])
			}
			// No line info (e.g., stripped function) — don't add source prefix.
			return ""
		}
		idx--
	}
	return ""
}
