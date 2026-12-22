package vm

// Upvalue management

// findOpenUpvalue returns the open upvalue already bound to the given stack
// index, or nil if no closure has captured that slot yet.
func (vm *VM) findOpenUpvalue(stackIdx int) *Upvalue {
	for _, uv := range vm.openUpvalues {
		if uv.stackIdx == stackIdx {
			return uv
		}
	}
	return nil
}

// findOrCreateUpvalue returns an existing open upvalue for the given stack
// index, or creates a new one if none exists yet.
func (vm *VM) findOrCreateUpvalue(stackIdx int) *Upvalue {
	if uv := vm.findOpenUpvalue(stackIdx); uv != nil {
		return uv
	}

	// Create new open upvalue
	uv := NewOpenUpvalue(vm, stackIdx)
	vm.addOpenUpvalue(uv)
	return uv
}

// addOpenUpvalue records a new open upvalue.
func (vm *VM) addOpenUpvalue(uv *Upvalue) {
	vm.openUpvalues = append(vm.openUpvalues, uv)
	vm.openUpvalueEnd = max(vm.openUpvalueEnd, uv.stackIdx+1)
}

// tbcPending reports whether a to-be-closed variable is waiting at or above the
// given stack level.
func (vm *VM) tbcPending(level int) bool {
	for _, idx := range vm.tbcVars {
		if idx >= level {
			return true
		}
	}
	return false
}

// closeUpvalues closes all open upvalues at or above the given stack level,
// then calls __close metamethods on any to-be-closed variables in that range.
func (vm *VM) closeUpvalues(level int) {
	vm.closeUpvaluesWithError(level, Nil, false)
}

func (vm *VM) closeUpvaluesWithError(level int, errVal Value, hasError bool) {
	// Close all upvalues with stack index >= level
	vm.closeOpenUpvalues(level)

	// Call __close metamethods on TBC variables in reverse order
	// (most recently declared first). Unlike callCloseHandlers (used in
	// protected/error-recovery contexts), handlers here are NOT individually
	// protected: if one errors, the panic propagates immediately and the
	// chain stops. This matches Lua 5.4 behavior where __close errors in
	// unprotected scope exit stop the chain. If a ProtectedCall is active,
	// its recovery will pick up any remaining TBC vars still in vm.tbcVars
	// and close them with callCloseHandlers (which IS individually protected).
	//
	// We remove each entry from vm.tbcVars one at a time before calling
	// its handler, so that (a) already-called entries aren't re-closed by
	// ProtectedCall recovery, and (b) not-yet-called entries remain in
	// vm.tbcVars for ProtectedCall recovery to find.

	// Partition: find which entries are >= level and which are below.
	// We'll process the >= level ones in reverse but need to track them
	// by their position in vm.tbcVars.
	var tbcIndices []int // positions in vm.tbcVars that are >= level
	for i, idx := range vm.tbcVars {
		if idx >= level {
			tbcIndices = append(tbcIndices, i)
		}
	}
	// Process in reverse order (most recently declared first).
	for j := len(tbcIndices) - 1; j >= 0; j-- {
		pos := tbcIndices[j]
		stackIdx := vm.tbcVars[pos]
		// Remove this entry from vm.tbcVars before calling the handler.
		vm.tbcVars = append(vm.tbcVars[:pos], vm.tbcVars[pos+1:]...)
		// Update remaining positions in tbcIndices since we shifted elements.
		for k := 0; k < j; k++ {
			if tbcIndices[k] > pos {
				tbcIndices[k]--
			}
		}
		vm.callCloseMetamethod(stackIdx, errVal, hasError)
	}
}

// callCloseHandlers runs the __close metamethods of every pending to-be-closed
// variable at or above the given stack level, most recently declared first.
// Each call is individually protected, so all handlers run even if some error;
// an error replaces the one later handlers receive. It returns the panic value
// of the last handler that errored, or nil.
//
// Each entry leaves vm.tbcVars only when its handler is about to run (like
// poptbclist in luaF_close). A handler that yields therefore leaves the
// remaining variables where CloseAllTBC finds them if the coroutine is closed
// instead of resumed.
//
// Panics that are not errors (see passesProtection) end the pass and
// propagate to the caller. The exception is a self-close when endOnSelfClose
// is set, because the coroutine is being closed by somebody else: with no
// coroutine body left to terminate, it only ends the pass.
func (vm *VM) callCloseHandlers(level int, errVal Value, hasError, useMsgHandler, endOnSelfClose bool) (lastErr interface{}) {
	savedCallStackLen := len(vm.callStack)
	savedTop := vm.top
	defer func() { vm.top = savedTop }()

	// A handler that errors may leave to-be-closed variables of its own
	// behind; they are next in line and are closed with that error. nested
	// holds, for each level of such leftovers, the length vm.tbcVars had
	// below it. The callStack is unwound between handlers, so checkCallDepth
	// never sees a handler that keeps declaring variables and erroring:
	// charge each level to the close chain, which bounds it.
	var nested []int
	defer func() {
		for range nested {
			vm.ExitCloseChain()
		}
	}()

	recordError := func(r interface{}) {
		r = vm.locatePanic(r)
		lastErr = r
		hasError = true
		errVal = panicErrorValue(r)
		if useMsgHandler && vm.msgHandler.IsNil() && !vm.disarmedMsgHandler.IsNil() {
			// Already handled at a boundary inside the __close handler.
			vm.msgHandler = vm.disarmedMsgHandler
			vm.disarmedMsgHandler = Nil
			errVal = vm.msgHandlerResult
		} else if useMsgHandler && !vm.msgHandler.IsNil() {
			// Every error raised by a handler goes through xpcall's message
			// handler, even one that re-raises the value it was given.
			errStack := make([]callFrame, len(vm.callStack))
			copy(errStack, vm.callStack)
			msgh := vm.msgHandler
			vm.msgHandler = Nil
			vm.callMsgHandler(msgh, errVal, errStack)
			vm.msgHandler = msgh
			errVal = vm.msgHandlerResult
		}
		// Restore call stack in case the panic left it dirty
		if len(vm.callStack) > savedCallStackLen {
			vm.callStack = vm.callStack[:savedCallStackLen]
		}
	}

	for {
		pos := len(vm.tbcVars) - 1
		if pos < 0 || vm.tbcVars[pos] < level {
			return lastErr
		}
		stackIdx := vm.tbcVars[pos]
		vm.tbcVars = vm.tbcVars[:pos]
		for len(nested) > 0 && pos < nested[len(nested)-1] {
			nested = nested[:len(nested)-1]
			vm.ExitCloseChain()
		}

		// Run the handler above the variable being closed. A leftover variable
		// of a failed handler sits above savedTop, with others possibly
		// between the two.
		vm.top = savedTop
		if stackIdx >= vm.top {
			vm.top = stackIdx + 1
		}
		errored := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					if sc, ok := r.(CoroutineSelfClose); ok && endOnSelfClose {
						// The self-close has run the remaining handlers.
						if sc.HasErr {
							lastErr = sc.Err
						}
						return
					}
					if vm.passesProtection(r) {
						panic(r)
					}
					errored = true
					recordError(r)
				}
			}()
			vm.callCloseMetamethod(stackIdx, errVal, hasError)
		}()
		if !errored {
			continue
		}

		// The failed handler's frames are gone and later handlers reuse their
		// slots, so detach the variables its closures captured.
		vm.closeOpenUpvalues(savedTop)
		if len(vm.tbcVars) > pos {
			if vm.EnterCloseChain() {
				vm.ExitCloseChain()
				vm.tbcVars = vm.tbcVars[:pos]
				recordError(&LuaError{Value: NewString(vm.runtimeError("%s", "C stack overflow").Error())})
				continue
			}
			nested = append(nested, pos)
		}
	}
}

// closeHandlersProtected is callCloseHandlers for the end of a protected call
// that failed. Go recursion through nested protected calls inside
// __close handlers is bounded by the close chain, which reports a "C stack
// overflow" instead of running the handlers once it is exhausted.
func (vm *VM) closeHandlersProtected(level int, errVal Value, hasError bool, useMsgHandler bool) interface{} {
	defer vm.ExitCloseChain()
	if vm.EnterCloseChain() {
		n := len(vm.tbcVars)
		for n > 0 && vm.tbcVars[n-1] >= level {
			n--
		}
		if n == len(vm.tbcVars) {
			return nil
		}
		vm.tbcVars = vm.tbcVars[:n]
		return &LuaError{Value: NewString(vm.runtimeError("%s", "C stack overflow").Error())}
	}
	return vm.callCloseHandlers(level, errVal, hasError, useMsgHandler, false)
}

// closeOpenUpvalues closes every open upvalue at or above the given stack level.
func (vm *VM) closeOpenUpvalues(level int) {
	if vm.openUpvalueEnd <= level {
		return
	}
	end := 0
	remaining := vm.openUpvalues[:0]
	for _, uv := range vm.openUpvalues {
		if uv.stackIdx >= level {
			uv.Close()
		} else {
			remaining = append(remaining, uv)
			end = max(end, uv.stackIdx+1)
		}
	}
	vm.openUpvalues = remaining
	vm.openUpvalueEnd = end
}

// CloseAllTBC closes all to-be-closed variables in the VM.
// Used when a coroutine is closed externally (coroutine.close).
// If any __close handler panics, the last panic is re-raised after
// all handlers have run, so the error propagates to runCoroutine.
func (vm *VM) CloseAllTBC() {
	// Closing on behalf of coroutine.close: once this pass is over the
	// coroutine only unwinds. Take the flag now, so a pass nested in one of
	// the handlers (a self-close, os.exit) is not mistaken for this one.
	closing := vm.closingCoroutine
	vm.closingCoroutine = false

	var lastErr interface{}
	if len(vm.tbcVars) > 0 {
		lastErr = vm.closeDetachedTBC(Nil, false, closing)
	}
	if closing {
		vm.coroutineClosed = true
	}
	if lastErr != nil {
		panic(lastErr)
	}
}

// closeDetachedTBC runs every pending __close handler the way lua_closethread
// does: outside the frames that declared the variables, without the message
// handler of any xpcall those frames were in, and unable to yield.
func (vm *VM) closeDetachedTBC(errVal Value, hasError, endOnSelfClose bool) (lastErr interface{}) {
	// Lua 5.4 does not expose the coroutine's previously suspended frames to
	// debug.getinfo/debug.traceback from inside these handlers, so detach the
	// old call stack while they execute. vm.top is preserved so new frames
	// start above the TBC variables.
	savedCallStack := vm.callStack
	savedMsgHandler := vm.msgHandler
	vm.callStack = nil
	vm.msgHandler = Nil
	defer func() {
		vm.callStack = savedCallStack
		vm.msgHandler = savedMsgHandler
	}()
	exit := vm.EnterNonYieldable()
	defer exit()

	return vm.callCloseHandlers(0, errVal, hasError, false, endOnSelfClose)
}

// callCloseMetamethod calls the __close metamethod on a TBC variable.
// errVal is the error object on error paths. hasError distinguishes a normal
// close (no error object; __close receives only the object) from an error close
// (__close receives object plus errVal, even when errVal is itself nil — e.g.
// error(nil)). This mirrors Lua 5.5 lfunc.c callclosemethod, which pushes the
// error argument only when err != NULL.
func (vm *VM) callCloseMetamethod(stackIdx int, errVal Value, hasError bool) {
	val := vm.stack[stackIdx]
	// nil and false are always OK (no __close needed)
	if val.IsNil() || (val.IsBool() && !val.AsBool()) {
		return
	}
	// Look for __close in table or userdata metatable
	var closeFunc Value
	if val.IsTable() {
		t := val.AsTable()
		mt := t.Metatable()
		if mt == nil {
			// Check type-level metatable (threads have no per-instance metatable)
			mt = vm.GetTypeMeta(val)
		}
		if mt != nil {
			closeFunc = mt.Get(metaClose)
		}
	} else if ud := val.AsUserdata(); ud != nil {
		mt := ud.Metatable()
		if mt != nil {
			closeFunc = mt.Get(metaClose)
		}
	} else {
		// Check type-level metatable (e.g. debug.setmetatable(0, {__close=...}))
		typeMT := vm.GetTypeMeta(val)
		if typeMT != nil {
			closeFunc = typeMT.Get(metaClose)
		}
	}
	if !closeFunc.IsNil() {
		vm.pending.suppressTracebackName = hasError || len(vm.callStack) == 0
		// Lua 5.5: __close receives only the object on a normal close, and
		// (object, errobj) on an error close. On the normal path there is no
		// error object, so omit the second argument entirely (matching lfunc.c
		// callclosemethod which only pushes the error when err != NULL).
		var err error
		if hasError {
			// Reference substitutes a nil error object with the string
			// "<no error object>" in luaG_errormsg, i.e. before the throw
			// unwinds, so a __close handler running during that unwind already
			// sees the string and can tell an error(nil) exit from a normal one.
			if errVal.IsNil() {
				errVal = NewString("<no error object>")
			}
			_, err = vm.callMetamethodArgs("close", closeFunc, val, errVal)
		} else {
			_, err = vm.callMetamethodArgs("close", closeFunc, val)
		}
		if err != nil {
			panic(err.Error())
		}
		return
	}
	// Value was registered as TBC but __close is now missing (removed at
	// runtime or metatable changed). Generate a LuaError with source location
	// to match Lua 5.4 behavior.
	panic(&LuaError{Value: NewString(vm.runtimeError("attempt to call a nil value (metamethod 'close')").Error())})
}
