package vm

import (
	"errors"
	"fmt"
	"strings"
)

// runtimeError creates a formatted error prefixed with the current source location (source:line:).
func (vm *VM) runtimeError(format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if len(vm.callStack) > 0 {
		frame := &vm.callStack[len(vm.callStack)-1]
		if frame.closure != nil {
			proto := frame.closure.Proto
			pc := frame.pc - 1
			if pc >= 0 && pc < len(proto.Lines) {
				return fmt.Errorf("%s:%d: %s", shortSrc(proto.Source), proto.Lines[pc], msg)
			}
			if proto.Source != "" {
				// Stripped functions have no line info; use "?" per Lua 5.5
				// (Lua 5.4 used -1; 5.5 changed to "?").
				return fmt.Errorf("%s:?: %s", shortSrc(proto.Source), msg)
			}
		}
	}
	return fmt.Errorf("%s", msg)
}

// callerLocationPrefix returns the "source:line: " prefix for the Lua frame
// that called the current (top-of-stack) native function, mirroring Lua's
// luaL_where(L, 1). Returns "" when there is no such caller, the caller is
// itself a native frame, or the caller has no source info.
func (vm *VM) callerLocationPrefix() string {
	// The top frame is the native function that panicked; the frame below it
	// is its caller. If that caller is also native (e.g., pcall calling type),
	// luaL_where adds nothing.
	n := len(vm.callStack)
	if n < 2 {
		return ""
	}
	callerFrame := &vm.callStack[n-2]
	if callerFrame.closure == nil {
		return ""
	}
	proto := callerFrame.closure.Proto
	pc := callerFrame.pc - 1
	if pc >= 0 && pc < len(proto.Lines) {
		return fmt.Sprintf("%s:%d: ", shortSrc(proto.Source), proto.Lines[pc])
	}
	// Stripped functions have no line info; luaL_where adds no position
	// when currentline is not positive.
	return ""
}

// AddCallerLocation prepends the calling Lua frame's source:line: prefix
// to a plain error message from a native function. This mirrors Lua 5.4's
// luaG_addinfo / luaL_where(L, 1) which adds the caller location to stdlib errors.
// Only adds the prefix if the immediate caller of the erroring native function
// is a Lua frame (not another native function like pcall). If the message
// already carries that exact prefix it is not duplicated — guarding against
// re-prefixing an error that was already positioned at its origin.
func (vm *VM) AddCallerLocation(msg string) string {
	prefix := vm.callerLocationPrefix()
	if prefix == "" || strings.HasPrefix(msg, prefix) {
		return msg
	}
	return prefix + msg
}

// locatePanic positions a recovered luaL_error-style string panic at the
// Lua frame that called the raising native function, while that frame is
// still on vm.callStack, and returns it as an error so no later boundary
// positions it again against a different stack. Other panic values are
// returned unchanged. Recovery sites that keep unwinding after recovering
// -- the __close loops -- must call it first: ProtectedCall adds the prefix
// itself, but only from the stack it sees when the panic reaches it.
func (vm *VM) locatePanic(r interface{}) interface{} {
	if s, ok := r.(string); ok {
		return errors.New(vm.AddCallerLocation(s))
	}
	return r
}

// PrependCallerLocation unconditionally prepends the caller's source:line:
// prefix (luaL_where(L, 1)) to msg, even when msg already begins with that
// exact prefix. coroutine.wrap re-raises string errors this way: Lua's
// luaB_auxwrap concatenates luaL_where(L, 1) onto the propagated error
// unconditionally, so an error whose origin line matches the wrap call site
// legitimately shows the prefix twice.
func (vm *VM) PrependCallerLocation(msg string) string {
	return vm.callerLocationPrefix() + msg
}

// CallerFuncName inspects the calling Lua frame's bytecode to determine the
// name under which the current native function was called. This mirrors
// Lua 5.4's luaG_funcnamefromcode behavior. Returns (name, nameWhat) where
// nameWhat is "global", "field", "method", "local", "upvalue", or "".
// Returns ("", "") if the name cannot be determined; a call through an
// empty-string key has an empty name but a non-empty nameWhat.
func (vm *VM) CallerFuncName() (name, nameWhat string) {
	n := len(vm.callStack)
	if n < 2 {
		return "", ""
	}
	// The top frame is the native function. The frame below is the Lua caller.
	callerFrame := &vm.callStack[n-2]
	if callerFrame.closure == nil {
		return "", ""
	}
	return vm.funcNameFromCall(callerFrame)
}

// ArgErrorFuncName resolves the name of the current native function for use
// in argument error messages, matching Lua 5.4's luaL_argerror behavior.
// It first tries bytecode resolution (CallerFuncName). If that fails (e.g.,
// when called via pcall), it falls back to searching globals for the function
// value (pushglobalfuncname equivalent). Returns ("?", "") if neither works.
func (vm *VM) ArgErrorFuncName() (name, nameWhat string) {
	name, nameWhat = vm.CallerFuncName()
	if nameWhat != "" {
		return name, nameWhat
	}
	n := len(vm.callStack)
	if n > 0 {
		// A metamethod dispatched without a naming instruction at the
		// caller's pc (__close from OP_CLOSE or OP_RETURN) carries its name
		// on the frame, as getinfo already uses for Lua handlers. Like
		// reference funcnamefromcall, only a Lua caller names it, and a
		// close run while unwinding an error has no name.
		if fr := &vm.callStack[n-1]; fr.callName != "" && !fr.suppressTracebackName &&
			n >= 2 && vm.callStack[n-2].closure != nil {
			return fr.callName, fr.callNameWhat.String()
		}
		// Bytecode resolution failed — try global table lookup.
		fn := vm.callStack[n-1].function()
		if resolved, ok := vm.lookupNativeFuncName(fn); ok {
			return resolved, ""
		}
	}
	return "?", ""
}

// ArgErrorExtraArgs returns how many arguments __call metamethods prepended
// to the current native function's arguments (debug.getinfo's extraargs).
// Lua 5.5's luaL_argerror reports those as "extra argument" and leaves them
// out of the number of any other argument.
func (vm *VM) ArgErrorExtraArgs() int {
	if n := len(vm.callStack); n > 0 {
		return int(vm.callStack[n-1].extraArgs)
	}
	return 0
}

// ObjTypeName returns the type name the VM uses in its runtime errors
// ("attempt to index a X value"), matching luaT_objtypename: a string __name
// metafield is honoured only for a table or a full userdata with its own
// metatable. A type metatable (strings, numbers, functions, threads, ...)
// never renames the value here, so a thread is always "thread".
//
// Library argument errors follow luaL_typeerror instead, which reads __name
// from any metatable, type metatables included; stdlib has its own helper
// for that.
func (vm *VM) ObjTypeName(v Value) string {
	if (v.IsTable() && !v.isThread()) || v.AsUserdata() != nil {
		if name := vm.getMetafield(v, MetaName); name.IsString() {
			return name.AsString()
		}
	}
	return v.Type()
}

// varInfo returns a parenthesized context string like " (global 'bbbb')" for
// the value in the given register at the current PC, by inspecting the bytecode.
// Returns "" if the name cannot be determined. This mirrors Lua 5.4's varinfo()
// in ldebug.c.
func (vm *VM) varInfo(reg int) string {
	if len(vm.callStack) > 0 {
		frame := &vm.callStack[len(vm.callStack)-1]
		if frame.closure != nil {
			proto := frame.closure.Proto
			pc := frame.pc - 1
			name, what := regObjName(proto, pc, reg)
			// Guard on 'what', not 'name': regObjName signals "not found" with
			// an empty 'what', so an empty 'name' with a non-empty 'what' is a
			// legitimately-empty constant (e.g. 0 & "" -> "(constant '')").
			if what != "" {
				return fmt.Sprintf(" (%s '%s')", what, name)
			}
		}
	}
	return ""
}

// runtimeErrorForNumber creates a "number has no integer representation" error
// that includes the name of the offending value (e.g., "field 'huge'")
// when it can be determined from the bytecode, matching Lua 5.4's luaG_forerror.
func (vm *VM) runtimeErrorForNumber(reg int) error {
	if len(vm.callStack) > 0 {
		frame := &vm.callStack[len(vm.callStack)-1]
		if frame.closure != nil {
			proto := frame.closure.Proto
			pc := frame.pc - 1
			name, what := regObjName(proto, pc, reg)
			// Guard on 'what' (the empty string is a valid constant name).
			if what != "" {
				return vm.runtimeError("number (%s '%s') has no integer representation", what, name)
			}
		}
	}
	return vm.runtimeError("number has no integer representation")
}

// passesProtection reports whether a recovered panic must be re-raised
// unchanged instead of being turned into a Lua error. Every recover that runs
// between Lua code and the host (or the coroutine runner) has to ask it first:
//
//   - LuaExitError: os.exit ends the script, whatever it is called from.
//   - CoroutineSelfClose: coroutine.close on the running coroutine terminates
//     the entire coroutine, not just the innermost protected call.
//   - anything raised once coroutine.close has finished closing this
//     coroutine: its suspended frames are only unwinding.
func (vm *VM) passesProtection(r interface{}) bool {
	if vm.coroutineClosed {
		return true
	}
	switch r.(type) {
	case *LuaExitError, CoroutineSelfClose:
		return true
	}
	return false
}

// panicErrorValue returns the Lua error object for a recovered panic value.
func panicErrorValue(r interface{}) Value {
	if le, ok := r.(*LuaError); ok {
		return le.Value
	}
	return NewString(fmt.Sprintf("%v", r))
}

// panicError returns a recovered panic value as a Go error, preserving a
// *LuaError so the original Lua error object survives.
func panicError(r interface{}) error {
	if le, ok := r.(*LuaError); ok {
		return le
	}
	return fmt.Errorf("%v", r)
}
