package vm

import (
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"

	"github.com/iceisfun/golua/v2/compiler"
)

// makeClosure instantiates subProto as a closure of the running frame, binding
// each upvalue either to a live stack slot or to one of the enclosing closure's
// upvalues. Kept out of the execute() dispatch switch to keep the switch body
// readable; OP_CLOSURE is rare enough that the call costs nothing. Lifting it
// does shrink execute(), but do not read a benchmark win into that -- see the
// code-placement caveat in PERF.md.
func (vm *VM) makeClosure(frame *callFrame, subProto *compiler.Proto) *Closure {
	// A single fresh stack capture (`function() return i end`) is by far the
	// most common closure shape, and the only one that can safely share an
	// allocation with its upvalue — see closureWithUpvalue.
	if len(subProto.Upvalues) == 1 && subProto.Upvalues[0].InStack {
		idx := frame.base + subProto.Upvalues[0].Index
		if existing := vm.findOpenUpvalue(idx); existing != nil {
			cl := NewClosure(subProto)
			cl.Upvalues[0] = existing
			return cl
		}
		cl, uv := newFusedClosure(vm, subProto, idx)
		vm.addOpenUpvalue(uv)
		return cl
	}

	cl := NewClosure(subProto)
	for i, uvDesc := range subProto.Upvalues {
		if uvDesc.InStack {
			// Capture from current stack
			cl.Upvalues[i] = vm.findOrCreateUpvalue(frame.base + uvDesc.Index)
		} else {
			// Capture from enclosing closure's upvalues
			cl.Upvalues[i] = frame.closure.Upvalues[uvDesc.Index]
		}
	}
	return cl
}

// call invokes a closure with the given arguments and returns results.
func (vm *VM) call(closure *Closure, args []Value) ([]Value, error) {
	vm.checkCallDepth()

	proto := closure.Proto

	// Set up the stack frame
	base := vm.top
	savedTop := vm.top
	vm.ensureStack(base + proto.MaxStack + stackSafetyMargin)

	// Handle varargs
	numParams := proto.NumParams
	numArgs := len(args)
	numVararg := 0
	var varargSlice []Value

	if proto.IsVarArg {
		// Copy fixed params first
		for i := 0; i < numParams && i < numArgs; i++ {
			vm.stack[base+i] = args[i]
		}
		// Nil-fill missing fixed params
		for i := numArgs; i < numParams; i++ {
			vm.stack[base+i] = Nil
		}
		// Store varargs in a Go slice to prevent cross-frame overlap.
		// Previously stored on the shared stack at base+MaxStack+256, but
		// callee frames could overwrite caller varargs.
		if numArgs > numParams {
			numVararg = numArgs - numParams
			varargSlice = make([]Value, numVararg)
			copy(varargSlice, args[numParams:numParams+numVararg])
		}

		// Lua 5.5: a "..." in the parlist reserves a vararg-table register
		// at NumParams. A named vararg materializes a real table there; a
		// plain "..." reserves a hidden slot that must read back as nil
		// (it is never written by any instruction, so clear stale data).
		if proto.HasNamedVarArg {
			vm.stack[base+proto.VarArgReg] = vm.createVarArgTable(varargSlice, numVararg)
		} else if proto.HasVarArgSlot {
			vm.stack[base+numParams] = Nil
		}
	} else {
		// Non-vararg: copy args, nil-fill rest
		for i := 0; i < numParams && i < numArgs; i++ {
			vm.stack[base+i] = args[i]
		}
		for i := numArgs; i < numParams; i++ {
			vm.stack[base+i] = Nil
		}
	}

	// Push call frame
	frame := vm.pushFrame()
	frame.enterLua(closure, base, &vm.pending)
	frame.varargs = varargSlice

	// Update vm.top to point past this frame's registers
	// This ensures nested calls get non-overlapping stack regions
	vm.top = base + proto.MaxStack

	// Fire call hook after frame is pushed
	vm.fireCallHook()

	// Save and restore lastHookLine/lastHookPC around the function call.
	// In Lua 5.4, L->oldpc is per-function state (effectively restored when
	// returning to the caller). Without this, the called function's line
	// tracking would interfere with the caller's.
	savedHookLine := vm.lastHookLine
	savedHookPC := vm.lastHookPC
	// Reset for the new function. VARARGPREP (pc=0) is handled specially
	// in execute() to suppress its own line hook.
	if vm.hookMask != 0 {
		vm.lastHookLine = -1
		vm.lastHookPC = 0
	}

	// Execute
	results, err := vm.execute()
	if err != nil {
		vm.lastHookLine = savedHookLine
		vm.lastHookPC = savedHookPC
		if le, ok := err.(*LuaError); ok {
			panic(le)
		}
		panic(&LuaError{Value: NewString(err.Error())})
	}

	// Restore lastHookLine/lastHookPC so the caller continues with its own
	// line tracking. With a hook set, a Lua caller resumes as rethook leaves
	// it, which also covers a hook that the callee installed.
	if n := len(vm.callStack); vm.hookMask != 0 && n > 1 && vm.callStack[n-2].closure != nil {
		vm.hookReturnTo(&vm.callStack[n-2])
	} else {
		vm.lastHookLine = savedHookLine
		vm.lastHookPC = savedHookPC
	}

	// Pop call frame and restore top
	vm.callStack = vm.callStack[:len(vm.callStack)-1]
	vm.top = savedTop

	// Clear dead stack slots so Go's GC can collect objects
	// that were only reachable from the called function's frame.
	//
	// On error, defer clearing: ProtectedCall may need live stack values
	// for pending to-be-closed variables in this frame.
	if err == nil {
		clearEnd := base + proto.MaxStack
		if clearEnd > len(vm.stack) {
			clearEnd = len(vm.stack)
		}
		for i := vm.top; i < clearEnd; i++ {
			vm.stack[i] = Value{}
		}
	}

	return results, err
}

// needsPoll reports whether CheckInterrupt has anything to do. The dispatch loop
// asks it first, so that a VM without a cancellable context or a limit pays only
// a few loads per loop iteration and call.
func (vm *VM) needsPoll() bool {
	return vm.pollCtx || vm.pollLimits || vm.terminated.Load()
}

// CheckInterrupt checks for context cancellation and instruction limits.
// When neither ctx nor MaxInstructions is set, this is essentially free
// (two comparisons returning nil).
func (vm *VM) CheckInterrupt() error {
	if vm.terminated.Load() {
		return errTerminated
	}
	if vm.ctx != nil {
		if err := vm.ctx.Err(); err != nil {
			return fmt.Errorf("execution interrupted: %w", err)
		}
	}
	if vm.limits.MaxInstructions > 0 {
		vm.instrCount++
		if vm.instrCount > vm.limits.MaxInstructions {
			return fmt.Errorf("instruction limit exceeded: %d instructions",
				vm.limits.MaxInstructions)
		}
	}
	if vm.limits.GCStepInterval > 0 {
		vm.gcStepCounter++
		if vm.gcStepCounter >= vm.limits.GCStepInterval {
			vm.gcStepCounter = 0
			// Clear dead stack slots above vm.top to help Go's GC
			// collect objects that are only reachable from dead registers.
			for ci := vm.top; ci < len(vm.stack); ci++ {
				vm.stack[ci] = Nil
			}
			runtime.GC()
			runtime.GC()
			vm.processGcFinalizersOnly()
		}
	}
	return nil
}

// execute runs the current call frame until it returns.
func (vm *VM) execute() ([]Value, error) {
	// entryDepth is the call-stack depth at entry. Frames pushed above it by
	// the OP_CALL fast path are "in-loop" frames: their returns are handled
	// inside this dispatch loop (popInLoopFrame) instead of unwinding into Go
	// through vm.call. Frames at or below entryDepth still return to Go.
	entryDepth := len(vm.callStack)
	frame := &vm.callStack[len(vm.callStack)-1]
	proto := frame.closure.Proto
	code := proto.Code
	consts := frame.closure.ConstValues()

mainLoop:
	for {
		// Everything below caches state that a call out of this loop can change:
		// the call stack and the value stack may be reallocated, and a hook may
		// be installed. Reaching this point again re-derives all of it, and that
		// is where every instruction ends unless it says otherwise. Only a path
		// that cannot have run Lua code, a finalizer or a hook, nor resized
		// either stack, may use a plain 'continue' to go straight to the next
		// instruction.
		frame = &vm.callStack[len(vm.callStack)-1]

		if frame.pc >= len(code) {
			// The frame ran off the end of its code instead of executing a
			// return. Only a chunk dumped by GoLua up to v2.0.6 can do so: a
			// body whose last statement is an `if` ending in `return` had no
			// return after it then. The return event must still fire here —
			// otherwise hook-based counters lose one event per call to such
			// a function.
			if vm.hookMask&HookMaskReturn != 0 && !vm.inHook {
				lastPC := len(code) - 1
				if lastPC < 0 {
					lastPC = 0
				}
				// rethook reports the register the results would start at;
				// with no results that is the missing RETURN0's operand,
				// which the compiler would have set to nactvar.
				frame.ftransfer = int32(activeLocalCount(proto, lastPC) + 1)
				frame.ntransfer = 0
				vm.fireReturnHook()
			}
			if len(vm.callStack) > entryDepth {
				// In-loop frame: resume the caller without unwinding to Go.
				vm.popInLoopFrame(nil)
				frame = &vm.callStack[len(vm.callStack)-1]
				proto = frame.closure.Proto
				code = proto.Code
				consts = frame.closure.ConstValues()
				continue
			}
			return nil, nil
		}

		// With a hook set, instructions run one at a time: fire the hooks here,
		// where the frame is re-derived after them, and come back for the next.
		hooked := vm.hookMask != 0 || vm.hookSkipNext
		if hooked {
			frame.pc++ // hooks see the pc past the instruction, as it runs
			vm.traceInstruction(proto, frame.pc-1)
			frame = &vm.callStack[len(vm.callStack)-1]
			frame.pc--
		}
		stepped := false

		regs := vm.stack[frame.base:]
		// frame.pc is stored before each instruction runs, so anything that
		// inspects the frame sees it; the local copy only saves reloading it.
		// A path ending in 'continue' advances pc, any other one frame.pc.
		pc := frame.pc
		for {
			if uint(pc) >= uint(len(code)) || (hooked && stepped) {
				frame.pc = pc
				continue mainLoop
			}
			stepped = hooked

			inst := code[pc]
			pc++
			frame.pc = pc

			var cond bool // outcome of a comparison or test, for condJump
			op := inst.OpCode()

			switch op {
			case compiler.OP_MOVE:
				regs[inst.A()] = regs[inst.B()]
				continue

			case compiler.OP_LOADI:
				regs[inst.A()].setInt(int64(inst.SBx()))
				continue

			case compiler.OP_LOADF:
				regs[inst.A()].setFloatBits(math.Float64bits(float64(inst.SBx())))
				continue

			case compiler.OP_LOADK:
				regs[inst.A()] = consts[inst.Bx()]
				continue

			case compiler.OP_LOADKX:
				a := inst.A()
				// Next instruction is EXTRAARG with the constant index
				extra := code[frame.pc]
				frame.pc++
				ax := extra.Ax()
				vm.stack[frame.base+a] = consts[ax]

			case compiler.OP_LOADFALSE:
				regs[inst.A()] = False
				continue

			case compiler.OP_LFALSESKIP:
				regs[inst.A()] = False
				pc++
				continue

			case compiler.OP_LOADTRUE:
				regs[inst.A()] = True
				continue

			case compiler.OP_LOADNIL:
				a, b := inst.A(), inst.B()
				for i := a; i <= a+b; i++ {
					regs[i] = Nil
				}
				continue

			case compiler.OP_GETUPVAL:
				regs[inst.A()] = frame.closure.Upvalues[inst.B()].Get()
				continue

			case compiler.OP_SETUPVAL:
				frame.closure.Upvalues[inst.B()].Set(regs[inst.A()])
				continue

			case compiler.OP_GETTABUP:
				a, b, c := inst.A(), inst.B(), inst.C()
				table := frame.closure.Upvalues[b].Get()
				key := consts[c]
				if ct, ok := table.ptr.(*Table); ok && table.typ == typeTable && ct.metatable == nil && !ct.isThread {
					regs[a] = ct.Get(key)
					continue
				}
				// A thread is backed by a *Table, but it must not be indexed as
				// one: an _ENV upvalue holding a thread resolves through the
				// thread type metatable (or raises) like the other index paths.
				if t := table.AsTable(); t != nil && !table.isThread() {
					val, err := vm.tableGet(t, key)
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = val
				} else if mm := vm.getMetafield(table, MetaIndex); !mm.IsNil() {
					val, err := vm.resolveIndex(mm, table, key)
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = val
					frame = &vm.callStack[len(vm.callStack)-1]
				} else {
					uvName := ""
					if b < len(proto.Upvalues) {
						uvName = proto.Upvalues[b].Name
					}
					if uvName != "" {
						return nil, vm.runtimeError("attempt to index a %s value (upvalue '%s')", vm.ObjTypeName(table), uvName)
					}
					return nil, vm.runtimeError("attempt to index a %s value", vm.ObjTypeName(table))
				}

			case compiler.OP_GETTABLE:
				a, b, c := inst.A(), inst.B(), inst.C()
				table := regs[b]
				key := regs[c]
				if ct, ok := table.ptr.(*Table); ok && table.typ == typeTable && !ct.isThread {
					if ct.metatable == nil {
						regs[a] = ct.Get(key)
						continue
					} else {
						if val := ct.Get(key); !val.IsNil() {
							regs[a] = val
							continue
						}
						val, err := vm.tableGet(table.ptr.(LuaTable), key)
						if err != nil {
							return nil, err
						}
						vm.stack[frame.base+a] = val
					}
				} else if table.typ == typeTable && !table.AsTable().IsThread() {
					// A LuaTable implementation other than *Table.
					val, err := vm.tableGet(table.AsTable(), key)
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = val
					frame = &vm.callStack[len(vm.callStack)-1]
				} else if mm := vm.getMetafield(table, MetaIndex); !mm.IsNil() {
					// Type metatable __index
					val, err := vm.resolveIndex(mm, table, key)
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = val
					frame = &vm.callStack[len(vm.callStack)-1]
				} else {
					return nil, vm.runtimeError("attempt to index a %s value%s", vm.ObjTypeName(table), vm.varInfo(b))
				}

			case compiler.OP_GETI:
				a, b, c := inst.A(), inst.B(), inst.C()
				table := regs[b]
				if ct, ok := table.ptr.(*Table); ok && table.typ == typeTable && !ct.isThread {
					if ct.metatable == nil {
						regs[a] = ct.GetInt(c)
						continue
					} else {
						if val := ct.GetInt(c); !val.IsNil() {
							regs[a] = val
							continue
						}
						val, err := vm.tableGetInt(table.ptr.(LuaTable), c)
						if err != nil {
							return nil, err
						}
						vm.stack[frame.base+a] = val
					}
				} else if table.typ == typeTable && !table.AsTable().IsThread() {
					val, err := vm.tableGetInt(table.AsTable(), c)
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = val
					frame = &vm.callStack[len(vm.callStack)-1]
				} else if mm := vm.getMetafield(table, MetaIndex); !mm.IsNil() {
					val, err := vm.resolveIndex(mm, table, NewInt(int64(c)))
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = val
					frame = &vm.callStack[len(vm.callStack)-1]
				} else {
					return nil, vm.runtimeError("attempt to index a %s value%s", vm.ObjTypeName(table), vm.varInfo(b))
				}

			case compiler.OP_GETFIELD:
				a, b, c := inst.A(), inst.B(), inst.C()
				table := regs[b]
				key := proto.Constants[c].SVal
				if ct, ok := table.ptr.(*Table); ok && table.typ == typeTable && !ct.isThread {
					// Fast path: concrete *Table with no metatable (avoids interface assertions)
					if ct.metatable == nil {
						regs[a] = ct.GetString(key)
						continue
					} else if val, ok := ct.indexString(key, vm.MaxMetaDepth()); ok {
						regs[a] = val
						continue
					} else {
						val, err := vm.tableGetString(table.ptr.(LuaTable), key)
						if err != nil {
							return nil, err
						}
						vm.stack[frame.base+a] = val
					}
				} else if table.typ == typeTable && !table.AsTable().IsThread() {
					val, err := vm.tableGetString(table.AsTable(), key)
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = val
					frame = &vm.callStack[len(vm.callStack)-1]
				} else if mm := vm.getMetafield(table, MetaIndex); !mm.IsNil() {
					val, err := vm.resolveIndex(mm, table, NewString(key))
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = val
					frame = &vm.callStack[len(vm.callStack)-1]
				} else {
					return nil, vm.runtimeError("attempt to index a %s value%s", vm.ObjTypeName(table), vm.varInfo(b))
				}

			case compiler.OP_SETTABUP:
				a, b, c := inst.A(), inst.B(), inst.C()
				table := frame.closure.Upvalues[a].Get()
				key := consts[b]
				var value Value
				if inst.K() != 0 {
					value = consts[c]
				} else {
					value = vm.stack[frame.base+c]
				}
				if ct, ok := table.ptr.(*Table); ok && table.typ == typeTable && ct.metatable == nil && !ct.isThread {
					if err := ct.Set(key, value); err != nil {
						return nil, vm.runtimeError("%s", err)
					}
					continue
				}
				if t := table.AsTable(); t != nil && !table.isThread() {
					if err := vm.tableSet(t, key, value); err != nil {
						return nil, err
					}
				} else if mm := vm.getMetafield(table, MetaNewIndex); !mm.IsNil() {
					// A non-table _ENV (proxy userdata, string, ...) must still go
					// through __newindex, the way luaV_finishset does and the way
					// OP_GETTABUP already dispatches __index for reads.
					if mm.IsFunction() || mm.IsNativeFunc() {
						if _, err := vm.callMetamethod3("newindex", mm, table, key, value); err != nil {
							return nil, err
						}
					} else if t := mm.AsTable(); t != nil && !valueIsThread(mm) {
						if err := vm.tableSet(t, key, value); err != nil {
							return nil, err
						}
					} else if err := vm.newIndexValue(mm, key, value, vm.MaxMetaDepth()); err != nil {
						return nil, err
					}
					frame = &vm.callStack[len(vm.callStack)-1]
					proto = frame.closure.Proto
					code = proto.Code
					consts = frame.closure.ConstValues()
				} else {
					uvName := ""
					if a < len(proto.Upvalues) {
						uvName = proto.Upvalues[a].Name
					}
					if uvName != "" {
						return nil, vm.runtimeError("attempt to index a %s value (upvalue '%s')", vm.ObjTypeName(table), uvName)
					}
					return nil, vm.runtimeError("attempt to index a %s value", vm.ObjTypeName(table))
				}

			case compiler.OP_SETTABLE:
				a, b, c := inst.A(), inst.B(), inst.C()
				table := regs[a]
				key := regs[b]
				var value Value
				if inst.K() != 0 {
					value = consts[c]
				} else {
					value = regs[c]
				}
				if ct, ok := table.ptr.(*Table); ok && table.typ == typeTable && !ct.isThread {
					if ct.metatable == nil {
						if err := ct.Set(key, value); err != nil {
							return nil, vm.runtimeError("%s", err)
						}
						continue
					} else if err := vm.tableSet(table.ptr.(LuaTable), key, value); err != nil {
						return nil, err
					}
				} else if table.typ == typeTable && !table.AsTable().IsThread() {
					if err := vm.tableSet(table.AsTable(), key, value); err != nil {
						return nil, err
					}
					frame = &vm.callStack[len(vm.callStack)-1]
				} else if mm := vm.getMetafield(table, MetaNewIndex); !mm.IsNil() {
					if mm.IsFunction() || mm.IsNativeFunc() {
						_, err := vm.callMetamethod3("newindex", mm, table, key, value)
						if err != nil {
							return nil, err
						}
						frame = &vm.callStack[len(vm.callStack)-1]
						proto = frame.closure.Proto
						code = proto.Code
						consts = frame.closure.ConstValues()
					} else if mm.IsTable() {
						if tbl, ok := mm.AsTable().(*Table); ok && tbl.IsThread() {
							if err := vm.newIndexValue(mm, key, value, vm.MaxMetaDepth()); err != nil {
								return nil, err
							}
							frame = &vm.callStack[len(vm.callStack)-1]
							proto = frame.closure.Proto
							code = proto.Code
							consts = frame.closure.ConstValues()
						} else {
							if err := vm.tableSet(mm.AsTable(), key, value); err != nil {
								return nil, err
							}
						}
					} else {
						if err := vm.newIndexValue(mm, key, value, vm.MaxMetaDepth()); err != nil {
							return nil, err
						}
						frame = &vm.callStack[len(vm.callStack)-1]
						proto = frame.closure.Proto
						code = proto.Code
						consts = frame.closure.ConstValues()
					}
				} else {
					return nil, vm.runtimeError("attempt to index a %s value%s", vm.ObjTypeName(table), vm.varInfo(a))
				}

			case compiler.OP_SETI:
				a, b, c := inst.A(), inst.B(), inst.C()
				table := regs[a]
				var value Value
				if inst.K() != 0 {
					value = consts[c]
				} else {
					value = regs[c]
				}
				if ct, ok := table.ptr.(*Table); ok && table.typ == typeTable && !ct.isThread {
					if ct.metatable == nil {
						ct.SetInt(b, value)
						continue
					} else {
						if err := vm.tableSetInt(table.ptr.(LuaTable), b, value); err != nil {
							return nil, err
						}
					}
				} else if table.typ == typeTable && !table.AsTable().IsThread() {
					if err := vm.tableSetInt(table.AsTable(), b, value); err != nil {
						return nil, err
					}
					frame = &vm.callStack[len(vm.callStack)-1]
				} else if mm := vm.getMetafield(table, MetaNewIndex); !mm.IsNil() {
					if mm.IsFunction() || mm.IsNativeFunc() {
						_, err := vm.callMetamethod3("newindex", mm, table, NewInt(int64(b)), value)
						if err != nil {
							return nil, err
						}
						frame = &vm.callStack[len(vm.callStack)-1]
						proto = frame.closure.Proto
						code = proto.Code
						consts = frame.closure.ConstValues()
					} else if mm.IsTable() {
						if tbl, ok := mm.AsTable().(*Table); ok && tbl.IsThread() {
							if err := vm.newIndexValue(mm, NewInt(int64(b)), value, vm.MaxMetaDepth()); err != nil {
								return nil, err
							}
							frame = &vm.callStack[len(vm.callStack)-1]
							proto = frame.closure.Proto
							code = proto.Code
							consts = frame.closure.ConstValues()
						} else {
							if err := vm.tableSet(mm.AsTable(), NewInt(int64(b)), value); err != nil {
								return nil, err
							}
						}
					} else {
						if err := vm.newIndexValue(mm, NewInt(int64(b)), value, vm.MaxMetaDepth()); err != nil {
							return nil, err
						}
						frame = &vm.callStack[len(vm.callStack)-1]
						proto = frame.closure.Proto
						code = proto.Code
						consts = frame.closure.ConstValues()
					}
				} else {
					return nil, vm.runtimeError("attempt to index a %s value%s", vm.ObjTypeName(table), vm.varInfo(a))
				}

			case compiler.OP_SETFIELD:
				a, b, c := inst.A(), inst.B(), inst.C()
				table := regs[a]
				key := proto.Constants[b].SVal
				var value Value
				if inst.K() != 0 {
					value = consts[c]
				} else {
					value = regs[c]
				}
				if ct, ok := table.ptr.(*Table); ok && table.typ == typeTable && !ct.isThread {
					// Fast path: concrete *Table with no metatable. Pass the
					// cached constant Value so a first-time key needs no boxing.
					if ct.metatable == nil {
						ct.setStringValue(consts[b], value)
						continue
					} else if ct.replaceString(key, value) {
						continue // the field exists: no __newindex
					} else {
						if err := vm.tableSetString(table.ptr.(LuaTable), key, value); err != nil {
							return nil, err
						}
					}
				} else if table.typ == typeTable && !table.AsTable().IsThread() {
					if err := vm.tableSetString(table.AsTable(), key, value); err != nil {
						return nil, err
					}
					frame = &vm.callStack[len(vm.callStack)-1]
				} else if mm := vm.getMetafield(table, MetaNewIndex); !mm.IsNil() {
					if mm.IsFunction() || mm.IsNativeFunc() {
						_, err := vm.callMetamethod3("newindex", mm, table, NewString(key), value)
						if err != nil {
							return nil, err
						}
						frame = &vm.callStack[len(vm.callStack)-1]
						proto = frame.closure.Proto
						code = proto.Code
						consts = frame.closure.ConstValues()
					} else if mm.IsTable() {
						if tbl, ok := mm.AsTable().(*Table); ok && tbl.IsThread() {
							if err := vm.newIndexValue(mm, NewString(key), value, vm.MaxMetaDepth()); err != nil {
								return nil, err
							}
							frame = &vm.callStack[len(vm.callStack)-1]
							proto = frame.closure.Proto
							code = proto.Code
							consts = frame.closure.ConstValues()
						} else {
							if err := vm.tableSet(mm.AsTable(), NewString(key), value); err != nil {
								return nil, err
							}
						}
					} else {
						if err := vm.newIndexValue(mm, NewString(key), value, vm.MaxMetaDepth()); err != nil {
							return nil, err
						}
						frame = &vm.callStack[len(vm.callStack)-1]
						proto = frame.closure.Proto
						code = proto.Code
						consts = frame.closure.ConstValues()
					}
				} else {
					return nil, vm.runtimeError("attempt to index a %s value%s", vm.ObjTypeName(table), vm.varInfo(a))
				}

			case compiler.OP_NEWTABLE:
				a := inst.A()
				// IvABC: vB (bits 16-21, 6 bits) = hash log, vC (bits 22-31, 10 bits) = array size
				vB := inst.VB()
				vC := inst.VC()
				// An EXTRAARG follows, with the high bits of the array size if
				// k is set. Chunks dumped by GoLua up to v2.0.6 have one only if
				// k is set, holding the whole size (over MaxArgVC) with vC zero.
				if pc < len(code) && code[pc].OpCode() == compiler.OP_EXTRAARG {
					if inst.K() != 0 {
						extra := code[pc].Ax()
						if vC != 0 || extra <= compiler.MaxArgVC {
							extra *= compiler.MaxArgVC + 1
						}
						vC += extra
					}
					pc++
				}
				nHash := 0
				if vB > 0 {
					nHash = 1 << (vB - 1)
				}
				if vC > 0 || nHash > 0 {
					regs[a] = NewTable(NewTableWithSize(vC, nHash))
				} else {
					regs[a] = NewTable(NewEmptyTable())
				}
				continue

			case compiler.OP_SELF:
				a, b, c := inst.A(), inst.B(), inst.C()
				table := vm.stack[frame.base+b]
				vm.stack[frame.base+a+1] = table
				key := proto.Constants[c].SVal
				if ct, ok := table.ptr.(*Table); ok && table.typ == typeTable && !ct.isThread {
					if val, ok := ct.indexString(key, vm.MaxMetaDepth()); ok {
						regs[a] = val
						continue
					}
				}
				// A thread is backed by a *Table, but its metatable is the
				// thread type metatable: leave it to the getMetafield path.
				if t := table.AsTable(); t != nil && !t.IsThread() {
					val, err := vm.tableGetString(t, key)
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = val
				} else if table.IsString() && vm.state.stringMeta != nil {
					// String method call: resolve __index with the same chaining
					// and error reporting as the plain field path (luaV_finishget),
					// so ("s"):foo() and ("s").foo agree on non-table __index.
					idx := vm.state.stringMeta.Get(metaIndex)
					if idx.IsNil() {
						return nil, vm.runtimeError("attempt to index a %s value%s", vm.ObjTypeName(table), vm.varInfo(b))
					}
					var val Value
					var err error
					if idx.IsTable() && !valueIsThread(idx) {
						val, err = vm.tableGetString(idx.AsTable(), key)
					} else {
						val, err = vm.resolveIndex(idx, table, NewString(key))
					}
					if err != nil {
						return nil, err
					}
					// Resolving the chain can call back into Lua and grow the call stack.
					frame = &vm.callStack[len(vm.callStack)-1]
					proto = frame.closure.Proto
					code = proto.Code
					consts = frame.closure.ConstValues()
					vm.stack[frame.base+a] = val
				} else if ud := table.AsUserdata(); ud != nil {
					// Userdata method call: a table __index is read directly (the
					// common case for host objects); anything else runs the same
					// luaV_finishget chain as the plain field path.
					var index Value
					if mt := ud.Metatable(); mt != nil {
						index = mt.Get(metaIndex)
					}
					if index.IsNil() {
						return nil, vm.runtimeError("attempt to index a %s value%s", vm.ObjTypeName(table), vm.varInfo(b))
					}
					var val Value
					var err error
					if index.IsTable() && !valueIsThread(index) {
						val, err = vm.tableGetString(index.AsTable(), key)
					} else {
						val, err = vm.resolveIndex(index, table, NewString(key))
					}
					if err != nil {
						return nil, err
					}
					// Resolving the chain can call back into Lua and grow the call stack.
					frame = &vm.callStack[len(vm.callStack)-1]
					proto = frame.closure.Proto
					code = proto.Code
					consts = frame.closure.ConstValues()
					vm.stack[frame.base+a] = val
				} else if mm := vm.getMetafield(table, MetaIndex); !mm.IsNil() {
					val, err := vm.resolveIndex(mm, table, NewString(key))
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = val
					frame = &vm.callStack[len(vm.callStack)-1]
				} else {
					return nil, vm.runtimeError("attempt to index a %s value%s", vm.ObjTypeName(table), vm.varInfo(b))
				}

			case compiler.OP_ADDI:
				a, b := inst.A(), inst.B()
				sc := inst.SC()
				v := regs[b]
				if v.typ == typeInt {
					regs[a].setInt(v.ival() + int64(sc))
					pc++ // skip the MMBINI, as reference does on success
					continue
				} else if v.typ == typeFloat {
					regs[a].setFloatBits(math.Float64bits(v.fval() + float64(sc)))
					pc++
					continue
				} else {
					// Non-numeric: dispatch to the metamethod implied by the
					// following MMBINI. The compiler emits ADDI for both x + n
					// (TM_ADD) and the rewrite x - n → x + (-n) (TM_SUB), so the
					// tag must come from MMBINI rather than being hardcoded. The
					// MMBINI carries the user-written immediate (un-negated) in
					// its sB field — that's the value the metamethod must see.
					mmName := MetaAdd
					immForMM := int64(sc)
					flip := false
					if frame.pc < len(code) {
						nextInst := code[frame.pc]
						if nextInst.OpCode() == compiler.OP_MMBINI {
							mmName = decodeBytecodeMetamethodTag(nextInst.C()).String()
							immForMM = int64(nextInst.SB())
							flip = nextInst.K() == 1
						}
					}
					immVal := NewInt(immForMM)
					arg1, arg2 := v, immVal
					if flip {
						arg1, arg2 = immVal, v
					}
					if mm := vm.getArithMetamethod(arg1, arg2, mmName); !mm.IsNil() {
						result, err := vm.callMetamethod(MetaEvent(mmName), mm, arg1, arg2)
						if err != nil {
							return nil, err
						}
						vm.stack[frame.base+a] = result
						frame = &vm.callStack[len(vm.callStack)-1]
						proto = frame.closure.Proto
						code = proto.Code
						consts = frame.closure.ConstValues()
						// ADDI has fully handled the arithmetic metamethod (result
						// written to the destination register a). Skip the follow-up
						// OP_MMBINI so it does not invoke the metamethod a second
						// time — its operand register still holds the original
						// non-numeric value, so its skip guard would not fire.
						// (Bitwise-immediate ops SHLI/SHRI do NOT pre-handle their
						// metamethod and correctly fall through to MMBINI.)
						if frame.pc < len(code) && code[frame.pc].OpCode() == compiler.OP_MMBINI {
							frame.pc++
						}
					} else {
						return nil, vm.runtimeError("attempt to perform arithmetic on a %s value%s", vm.ObjTypeName(v), vm.varInfo(b))
					}
				}

			case compiler.OP_ADDK:
				v1, v2 := &regs[inst.B()], &consts[inst.C()]
				if v1.typ == typeInt && v2.typ == typeInt {
					regs[inst.A()].setInt(v1.ival() + v2.ival())
					pc++ // skip the MMBINK, as reference does on success
					continue
				}
				if v1.typ == typeFloat && v2.typ == typeFloat {
					regs[inst.A()].setFloatBits(math.Float64bits(v1.fval() + v2.fval()))
					pc++
					continue
				}
				if f1, f2, ok := asFloats(v1, v2); ok {
					regs[inst.A()].setFloatBits(math.Float64bits(f1 + f2))
					pc++
					continue
				}
				if err := vm.arithKInst(frame, inst, consts, code); err != nil {
					return nil, err
				}

			case compiler.OP_SUBK:
				v1, v2 := &regs[inst.B()], &consts[inst.C()]
				if v1.typ == typeInt && v2.typ == typeInt {
					regs[inst.A()].setInt(v1.ival() - v2.ival())
					pc++ // skip the MMBINK, as reference does on success
					continue
				}
				if v1.typ == typeFloat && v2.typ == typeFloat {
					regs[inst.A()].setFloatBits(math.Float64bits(v1.fval() - v2.fval()))
					pc++
					continue
				}
				if f1, f2, ok := asFloats(v1, v2); ok {
					regs[inst.A()].setFloatBits(math.Float64bits(f1 - f2))
					pc++
					continue
				}
				if err := vm.arithKInst(frame, inst, consts, code); err != nil {
					return nil, err
				}

			case compiler.OP_MULK:
				v1, v2 := &regs[inst.B()], &consts[inst.C()]
				if v1.typ == typeInt && v2.typ == typeInt {
					regs[inst.A()].setInt(v1.ival() * v2.ival())
					pc++ // skip the MMBINK, as reference does on success
					continue
				}
				if v1.typ == typeFloat && v2.typ == typeFloat {
					regs[inst.A()].setFloatBits(math.Float64bits(v1.fval() * v2.fval()))
					pc++
					continue
				}
				if f1, f2, ok := asFloats(v1, v2); ok {
					regs[inst.A()].setFloatBits(math.Float64bits(f1 * f2))
					pc++
					continue
				}
				if err := vm.arithKInst(frame, inst, consts, code); err != nil {
					return nil, err
				}

			case compiler.OP_DIVK:
				v1, v2 := &regs[inst.B()], &consts[inst.C()]
				if v1.typ == typeFloat && v2.typ == typeFloat {
					regs[inst.A()].setFloatBits(math.Float64bits(v1.fval() / v2.fval()))
					pc++ // skip the MMBINK, as reference does on success
					continue
				}
				if f1, f2, ok := asFloats(v1, v2); ok {
					regs[inst.A()].setFloatBits(math.Float64bits(f1 / f2))
					pc++
					continue
				}
				if err := vm.arithKInst(frame, inst, consts, code); err != nil {
					return nil, err
				}

			case compiler.OP_MODK, compiler.OP_IDIVK, compiler.OP_POWK:
				v1, v2 := &regs[inst.B()], &consts[inst.C()]
				if v1.typ == typeInt && v2.typ == typeInt && v2.ival() > 0 && op != compiler.OP_POWK {
					// Go truncates, so a negative remainder means the quotient
					// is one step short of the floor.
					q, r := v1.ival()/v2.ival(), v1.ival()%v2.ival()
					if r < 0 {
						q--
						r += v2.ival()
					}
					if op == compiler.OP_IDIVK {
						r = q
					}
					regs[inst.A()].setInt(r)
					pc++ // skip the MMBINK, as reference does on success
					continue
				}
				if err := vm.arithKInst(frame, inst, consts, code); err != nil {
					return nil, err
				}

			case compiler.OP_BANDK, compiler.OP_BORK, compiler.OP_BXORK:
				if v1, v2 := &regs[inst.B()], &consts[inst.C()]; v1.typ == typeInt && v2.typ == typeInt {
					i1, i2 := v1.ival(), v2.ival()
					switch op {
					case compiler.OP_BANDK:
						i1 &= i2
					case compiler.OP_BORK:
						i1 |= i2
					default: // OP_BXORK
						i1 ^= i2
					}
					regs[inst.A()].setInt(i1)
					pc++ // skip the MMBINK, as reference does on success
					continue
				}
				a, b, c := inst.A(), inst.B(), inst.C()
				v := vm.stack[frame.base+b]
				kv := consts[c]
				flip := !v.IsInt() && mmbinkFlipped(code, frame.pc)
				result, err := vm.bitwiseK(op, v, kv, b, flip)
				if err != nil {
					return nil, err
				}
				vm.stack[frame.base+a] = result
				if v.IsNumber() {
					frame.pc++ // no metamethod ran: skip the MMBINK
				}

			// R[A] := R[B] >> sC. (The shift-immediate opcodes carry the opposite
			// names here and in the binary format: this is what reference calls
			// OP_SHRI. Both operands mean the same thing in both encodings, so
			// undumping only swaps the opcode.)
			case compiler.OP_SHLI:
				a, b := inst.A(), inst.B()
				sc := inst.SC()
				v := vm.stack[frame.base+b]
				if !v.IsString() {
					if i, ok := v.ToInt(); ok {
						vm.stack[frame.base+a] = NewInt(shiftLeft(i, int64(-sc)))
						frame.pc++ // skip the MMBINI, as reference does on success
					} else if v.IsNumber() {
						return nil, vm.runtimeErrorForNumber(b)
					}
				}

			// R[A] := sC << R[B] (reference's OP_SHLI). The shift count is the
			// register operand here, so unlike the case above it is not a small
			// constant the code generator has already vetted: a negative count
			// shifts the other way and a large one clears the value.
			case compiler.OP_SHRI:
				a, b := inst.A(), inst.B()
				sc := inst.SC()
				v := vm.stack[frame.base+b]
				if !v.IsString() {
					if i, ok := v.ToInt(); ok {
						vm.stack[frame.base+a] = NewInt(shiftLeft(int64(sc), i))
						frame.pc++ // skip the MMBINI, as reference does on success
					} else if v.IsNumber() {
						return nil, vm.runtimeErrorForNumber(b)
					}
				}

			case compiler.OP_ADD:
				v1, v2 := &regs[inst.B()], &regs[inst.C()]
				if v1.typ == typeInt && v2.typ == typeInt {
					regs[inst.A()].setInt(v1.ival() + v2.ival())
					pc++ // skip the MMBIN, as reference does on success
					continue
				}
				if v1.typ == typeFloat && v2.typ == typeFloat {
					regs[inst.A()].setFloatBits(math.Float64bits(v1.fval() + v2.fval()))
					pc++
					continue
				}
				if f1, f2, ok := asFloats(v1, v2); ok {
					regs[inst.A()].setFloatBits(math.Float64bits(f1 + f2))
					pc++
					continue
				}
				if err := vm.arithInst(frame, inst); err != nil {
					return nil, err
				}

			case compiler.OP_SUB:
				v1, v2 := &regs[inst.B()], &regs[inst.C()]
				if v1.typ == typeInt && v2.typ == typeInt {
					regs[inst.A()].setInt(v1.ival() - v2.ival())
					pc++ // skip the MMBIN, as reference does on success
					continue
				}
				if v1.typ == typeFloat && v2.typ == typeFloat {
					regs[inst.A()].setFloatBits(math.Float64bits(v1.fval() - v2.fval()))
					pc++
					continue
				}
				if f1, f2, ok := asFloats(v1, v2); ok {
					regs[inst.A()].setFloatBits(math.Float64bits(f1 - f2))
					pc++
					continue
				}
				if err := vm.arithInst(frame, inst); err != nil {
					return nil, err
				}

			case compiler.OP_MUL:
				v1, v2 := &regs[inst.B()], &regs[inst.C()]
				if v1.typ == typeInt && v2.typ == typeInt {
					regs[inst.A()].setInt(v1.ival() * v2.ival())
					pc++ // skip the MMBIN, as reference does on success
					continue
				}
				if v1.typ == typeFloat && v2.typ == typeFloat {
					regs[inst.A()].setFloatBits(math.Float64bits(v1.fval() * v2.fval()))
					pc++
					continue
				}
				if f1, f2, ok := asFloats(v1, v2); ok {
					regs[inst.A()].setFloatBits(math.Float64bits(f1 * f2))
					pc++
					continue
				}
				if err := vm.arithInst(frame, inst); err != nil {
					return nil, err
				}

			case compiler.OP_DIV:
				v1, v2 := &regs[inst.B()], &regs[inst.C()]
				if v1.typ == typeFloat && v2.typ == typeFloat {
					regs[inst.A()].setFloatBits(math.Float64bits(v1.fval() / v2.fval()))
					pc++ // skip the MMBIN, as reference does on success
					continue
				}
				if f1, f2, ok := asFloats(v1, v2); ok {
					regs[inst.A()].setFloatBits(math.Float64bits(f1 / f2))
					pc++
					continue
				}
				if err := vm.arithInst(frame, inst); err != nil {
					return nil, err
				}

			case compiler.OP_MOD, compiler.OP_IDIV, compiler.OP_POW:
				v1, v2 := &regs[inst.B()], &regs[inst.C()]
				if v1.typ == typeInt && v2.typ == typeInt && v2.ival() > 0 && op != compiler.OP_POW {
					// Go truncates, so a negative remainder means the quotient
					// is one step short of the floor.
					q, r := v1.ival()/v2.ival(), v1.ival()%v2.ival()
					if r < 0 {
						q--
						r += v2.ival()
					}
					if op == compiler.OP_IDIV {
						r = q
					}
					regs[inst.A()].setInt(r)
					pc++ // skip the MMBIN, as reference does on success
					continue
				}
				if err := vm.arithInst(frame, inst); err != nil {
					return nil, err
				}

			case compiler.OP_BAND, compiler.OP_BOR, compiler.OP_BXOR,
				compiler.OP_SHL, compiler.OP_SHR:
				if v1, v2 := &regs[inst.B()], &regs[inst.C()]; v1.typ == typeInt && v2.typ == typeInt {
					i1, i2 := v1.ival(), v2.ival()
					switch op {
					case compiler.OP_BAND:
						i1 &= i2
					case compiler.OP_BOR:
						i1 |= i2
					case compiler.OP_BXOR:
						i1 ^= i2
					case compiler.OP_SHL:
						i1 = shiftLeft(i1, i2)
					default: // OP_SHR
						i1 = shiftLeft(i1, -i2)
					}
					regs[inst.A()].setInt(i1)
					pc++ // skip the MMBIN, as reference does on success
					continue
				}
				a, b, c := inst.A(), inst.B(), inst.C()
				v1 := vm.stack[frame.base+b]
				v2 := vm.stack[frame.base+c]
				result, err := vm.bitwise(op, v1, v2, b, c)
				if err != nil {
					return nil, err
				}
				vm.stack[frame.base+a] = result
				if v1.IsNumber() && v2.IsNumber() {
					frame.pc++ // no metamethod ran: skip the MMBIN
				}

			// The metamethod follow-ups that reference emits after an arithmetic
			// or bitwise instruction. GoLua's own code generator emits none of
			// them: its OP_ADD/OP_ADDK/OP_BANDK/... handlers resolve the
			// metamethod themselves and OP_ADDI skips the OP_MMBINI behind it, so
			// by the time one of these runs the work is already done — except
			// after OP_SHLI/OP_SHRI, which leave it to the OP_MMBINI here.
			//
			// An MMBIN*'s own A operand names the *left operand*, not the
			// destination. Reference takes the destination from the arithmetic
			// instruction the follow-up belongs to, which sits one word back
			// (lvm.c: "Instruction pi = *(pc - 2); StkId result = RA(pi)"); pc is
			// already past this instruction, so that is code[frame.pc-2].
			case compiler.OP_MMBIN, compiler.OP_MMBINI, compiler.OP_MMBINK:
				if op == compiler.OP_MMBINI {
					a := inst.A()
					sb := inst.SB()
					dest := a
					if frame.pc >= 2 {
						dest = code[frame.pc-2].A()
					}
					tag := decodeBytecodeMetamethodTag(inst.C())
					left := vm.stack[frame.base+a]
					right := NewInt(int64(sb))
					if inst.K() == 1 {
						left, right = right, left
					}
					skip := false
					switch tag {
					case compiler.TM_ADD, compiler.TM_SUB, compiler.TM_MUL, compiler.TM_MOD, compiler.TM_POW, compiler.TM_DIV, compiler.TM_IDIV:
						skip = left.IsNumber() && right.IsNumber()
					case compiler.TM_BAND, compiler.TM_BOR, compiler.TM_BXOR, compiler.TM_SHL, compiler.TM_SHR:
						_, ok1 := left.ToInt()
						_, ok2 := right.ToInt()
						skip = !left.IsString() && !right.IsString() && ok1 && ok2
					}
					if skip {
						break
					}
					mmName := tag.String()
					mm := vm.getArithMetamethod(left, right, mmName)
					if mm.IsNil() {
						if tag == compiler.TM_SHL || tag == compiler.TM_SHR || tag == compiler.TM_BAND || tag == compiler.TM_BOR || tag == compiler.TM_BXOR {
							if !left.IsNumber() {
								return nil, vm.runtimeError("attempt to perform bitwise operation on a %s value%s", vm.ObjTypeName(left), vm.varInfo(a))
							}
							return nil, vm.runtimeError("attempt to perform bitwise operation on a %s value", vm.ObjTypeName(right))
						}
						if !left.IsNumber() {
							return nil, vm.runtimeError("attempt to perform arithmetic on a %s value%s", vm.ObjTypeName(left), vm.varInfo(a))
						}
						return nil, vm.runtimeError("attempt to perform arithmetic on a %s value", vm.ObjTypeName(right))
					}
					result, err := vm.callMetamethod(MetaEvent(mmName), mm, left, right)
					if err != nil {
						return nil, err
					}
					// dest is another instruction's A field, so unlike an operand
					// of this one it is not covered by the frame window the
					// prototype's MaxStack reserved.
					vm.ensureStack(frame.base + dest)
					vm.stack[frame.base+dest] = result
				}

			case compiler.OP_UNM:
				a, b := inst.A(), inst.B()
				v := vm.stack[frame.base+b]
				if v.IsNumber() {
					if v.typ == typeInt {
						regs[a].setInt(-v.ival())
					} else {
						regs[a].setFloatBits(math.Float64bits(-v.fval()))
					}
					continue
				} else if mm := vm.getMetafield(v, MetaUnm); !mm.IsNil() {
					result, err := vm.callMetamethod(MetaEvent(MetaUnm), mm, v, v)
					if err != nil {
						return nil, err
					}
					vm.stack[frame.base+a] = result
				} else {
					return nil, vm.runtimeError("attempt to perform arithmetic on a %s value%s", vm.ObjTypeName(v), vm.varInfo(b))
				}

			case compiler.OP_BNOT:
				a, b := inst.A(), inst.B()
				v := vm.stack[frame.base+b]
				// Lua 5.4: bitwise ops do NOT coerce strings
				done := false
				if !v.IsString() {
					if i, ok := v.ToInt(); ok {
						vm.stack[frame.base+a] = NewInt(^i)
						done = true
					}
				}
				if !done {
					if mm := vm.getMetafield(v, MetaBNot); !mm.IsNil() {
						result, err := vm.callMetamethod(MetaEvent(MetaBNot), mm, v, v)
						if err != nil {
							return nil, err
						}
						vm.stack[frame.base+a] = result
					} else if v.IsNumber() {
						return nil, vm.runtimeErrorForNumber(b)
					} else {
						return nil, vm.runtimeError("attempt to perform bitwise operation on a %s value%s", vm.ObjTypeName(v), vm.varInfo(b))
					}
				}

			case compiler.OP_NOT:
				regs[inst.A()] = NewBool(!regs[inst.B()].ToBool())
				continue

			case compiler.OP_LEN:
				a, b := inst.A(), inst.B()
				v := vm.stack[frame.base+b]

				if v.IsString() {
					regs[a].setInt(int64(len(v.asString())))
					continue
				} else if ct, ok := v.ptr.(*Table); ok && v.typ == typeTable && ct.metatable == nil && !ct.isThread {
					regs[a].setInt(int64(ct.Len()))
					continue
				} else {
					// Check for __len metamethod
					op := MetaLen
					mm := vm.getMetafield(v, op)
					if !mm.IsNil() {
						res, err := vm.callMetamethod(MetaEvent(MetaLen), mm, v, v)
						if err != nil {
							return nil, err
						}
						vm.stack[frame.base+a] = res
					} else if v.IsTable() && !v.isThread() {
						vm.stack[frame.base+a] = NewInt(int64(v.AsTable().Len()))
					} else {
						return nil, vm.runtimeError("attempt to get length of a %s value%s", vm.ObjTypeName(v), vm.varInfo(b))
					}
				}

			case compiler.OP_CONCAT:
				a, b := inst.A(), inst.B()

				// Fast path: 2-operand string concat (most common case: s = s .. "x")
				if b == 2 {
					v1 := vm.stack[frame.base+a]
					v2 := vm.stack[frame.base+a+1]
					if v1.typ == typeString && v2.typ == typeString {
						s1 := v1.asString()
						s2 := v2.asString()
						// Guard the result size before allocating, exactly like the
						// multi-operand path below. Without this, an unbounded concat
						// (e.g. `s = s .. s` doubling) drives the result past what Go
						// can allocate and triggers an UNCATCHABLE runtime fatal OOM
						// that aborts the host process — a sandbox escape. The guard
						// turns it into a catchable Lua error.
						if len(s1) > (1<<30)-len(s2) {
							return nil, vm.runtimeError("string length overflow")
						}
						vm.stack[frame.base+a] = NewString(s1 + s2)
						break
					}
				}

				// Concatenate b values starting at R[A] which ends at R[A+b-1]
				// The original implementation was building a string directly.
				// To support __concat, we must check if simplification is possible.

				// Optimization: Check if all are string/number
				allStringOrNum := true
				totalLen := 0
				for i := 0; i < b; i++ {
					v := vm.stack[frame.base+a+i]
					if !v.IsString() && !v.IsNumber() {
						allStringOrNum = false
						break
					}
					if v.IsString() {
						l := len(v.AsString())
						if totalLen > (1<<30)-l {
							return nil, vm.runtimeError("string length overflow")
						}
						totalLen += l
					} else {
						if totalLen > (1<<30)-20 {
							return nil, vm.runtimeError("string length overflow")
						}
						totalLen += 20
					}
				}

				if allStringOrNum {
					var builder strings.Builder
					builder.Grow(totalLen)
					var num [numberBufLen]byte
					for i := 0; i < b; i++ {
						v := vm.stack[frame.base+a+i]
						if v.IsString() {
							builder.WriteString(v.AsString())
						} else {
							builder.Write(appendNumber(num[:0], v))
						}
					}
					vm.stack[frame.base+a] = NewString(builder.String())
				} else {
					// Fallback to pairwise concatenation to support __concat logic
					// Lua semantics: concat A..B..C is A..(B..C).
					// In lvm.c luaV_concat: "Lift semantic: the concatenation is performed from the last element to the first."

					// So loop from b-2 down to 0
					// buffer is at R[A + i] .. R[A+i+1]

					// Start with the last element
					if b >= 2 {
						current := vm.stack[frame.base+a+b-1]
						for i := b - 2; i >= 0; i-- {
							prev := vm.stack[frame.base+a+i]
							res, err := vm.concat(prev, current, a+i)
							if err != nil {
								return nil, err
							}
							current = res
						}
						vm.stack[frame.base+a] = current
					}
				}

			case compiler.OP_CLOSE:
				a := inst.A()
				vm.closeUpvalues(frame.base + a)

			case compiler.OP_TBC:
				// Mark variable as to-be-closed
				a := inst.A()
				val := vm.stack[frame.base+a]
				// Validate: nil and false are always OK; otherwise must have __close
				if !val.IsNil() && !(val.IsBool() && !val.AsBool()) {
					needErr := false
					if val.IsTable() {
						mt := val.AsTable().Metatable()
						if mt == nil {
							// Check type-level metatable (threads have no per-instance metatable)
							mt = vm.GetTypeMeta(val)
						}
						if mt == nil || mt.Get(metaClose).IsNil() {
							needErr = true
						}
					} else if ud := val.AsUserdata(); ud != nil {
						mt := ud.Metatable()
						if mt == nil || mt.Get(metaClose).IsNil() {
							needErr = true
						}
					} else {
						// Check type-level metatable (e.g. debug.setmetatable(0, {__close=...}))
						typeMT := vm.GetTypeMeta(val)
						if typeMT == nil || typeMT.Get(metaClose).IsNil() {
							needErr = true
						}
					}
					if needErr {
						varName := tbcVarName(frame.closure.Proto, a, frame.pc)
						return nil, vm.runtimeError("variable '%s' got a non-closable value", varName)
					}
				}
				vm.tbcVars = append(vm.tbcVars, frame.base+a)

			case compiler.OP_JMP:
				sj := inst.SJ()
				if sj < 0 && vm.needsPoll() {
					if err := vm.CheckInterrupt(); err != nil {
						return nil, err
					}
					// The check may have run finalizers.
					vm.callStack[len(vm.callStack)-1].pc = pc + sj
					continue mainLoop
				}
				pc += sj
				continue

			case compiler.OP_EQ:
				v1, v2 := &regs[inst.A()], &regs[inst.B()]
				if eq, ok := rawEqual(v1, v2); ok {
					cond = eq
					goto condJump
				}
				res, err := vm.equal(*v1, *v2)
				if err != nil {
					return nil, err
				}
				vm.skipUnless(res, inst)

			case compiler.OP_LT:
				v1, v2 := &regs[inst.A()], &regs[inst.B()]
				if v1.typ == typeInt && v2.typ == typeInt {
					cond = v1.ival() < v2.ival()
					goto condJump
				}
				if v1.typ == typeFloat && v2.typ == typeFloat {
					cond = v1.fval() < v2.fval()
					goto condJump
				}
				res, err := vm.lessThan(*v1, *v2)
				if err != nil {
					return nil, err
				}
				vm.skipUnless(res, inst)

			case compiler.OP_LE:
				v1, v2 := &regs[inst.A()], &regs[inst.B()]
				if v1.typ == typeInt && v2.typ == typeInt {
					cond = v1.ival() <= v2.ival()
					goto condJump
				}
				if v1.typ == typeFloat && v2.typ == typeFloat {
					cond = v1.fval() <= v2.fval()
					goto condJump
				}
				res, err := vm.lessEqual(*v1, *v2)
				if err != nil {
					return nil, err
				}
				vm.skipUnless(res, inst)

			case compiler.OP_EQK:
				v1, v2 := &regs[inst.A()], &consts[inst.B()]
				if eq, ok := rawEqual(v1, v2); ok {
					cond = eq
					goto condJump
				}
				res, err := vm.equal(*v1, *v2)
				if err != nil {
					return nil, err
				}
				vm.skipUnless(res, inst)

			case compiler.OP_EQI:
				// Only a number can equal the immediate, and no metamethod applies.
				v := &regs[inst.A()]
				if v.typ == typeInt {
					cond = v.ival() == int64(inst.SB())
				} else {
					cond = v.typ == typeFloat && v.fval() == float64(inst.SB())
				}
				goto condJump

			case compiler.OP_LTI:
				v := &regs[inst.A()]
				if v.typ == typeInt {
					cond = v.ival() < int64(inst.SB())
					goto condJump
				}
				if v.typ == typeFloat {
					cond = v.fval() < float64(inst.SB())
					goto condJump
				}
				res, err := vm.lessThan(*v, orderImmediate(inst))
				if err != nil {
					return nil, err
				}
				vm.skipUnless(res, inst)

			case compiler.OP_LEI:
				v := &regs[inst.A()]
				if v.typ == typeInt {
					cond = v.ival() <= int64(inst.SB())
					goto condJump
				}
				if v.typ == typeFloat {
					cond = v.fval() <= float64(inst.SB())
					goto condJump
				}
				res, err := vm.lessEqual(*v, orderImmediate(inst))
				if err != nil {
					return nil, err
				}
				vm.skipUnless(res, inst)

			case compiler.OP_GTI:
				v := &regs[inst.A()]
				if v.typ == typeInt {
					cond = v.ival() > int64(inst.SB())
					goto condJump
				}
				if v.typ == typeFloat {
					cond = v.fval() > float64(inst.SB())
					goto condJump
				}
				res, err := vm.lessThan(orderImmediate(inst), *v)
				if err != nil {
					return nil, err
				}
				vm.skipUnless(res, inst)

			case compiler.OP_GEI:
				v := &regs[inst.A()]
				if v.typ == typeInt {
					cond = v.ival() >= int64(inst.SB())
					goto condJump
				}
				if v.typ == typeFloat {
					cond = v.fval() >= float64(inst.SB())
					goto condJump
				}
				res, err := vm.lessEqual(orderImmediate(inst), *v)
				if err != nil {
					return nil, err
				}
				vm.skipUnless(res, inst)

			case compiler.OP_TEST:
				cond = regs[inst.A()].ToBool()
				goto condJump

			case compiler.OP_TESTSET:
				v := regs[inst.B()]
				if v.ToBool() != (inst.K() == 1) {
					pc++
				} else {
					regs[inst.A()] = v
				}
				continue

			case compiler.OP_CALL:
				if vm.needsPoll() {
					if err := vm.CheckInterrupt(); err != nil {
						return nil, err
					}
					// The check may have run finalizers.
					frame = &vm.callStack[len(vm.callStack)-1]
				}
				a, b, c := inst.A(), inst.B(), inst.C()
				// Fast path: a Lua-to-Lua call of a non-vararg closure with no
				// debug hooks active is flattened into this dispatch loop — push
				// the callee frame and continue, instead of recursing into
				// execute() through doCall/vm.call (which copies the arguments
				// through an intermediate buffer on the way in and the results
				// through another on the way out). The matching return is handled
				// by the OP_RETURN* cases, which pop frames above entryDepth
				// without leaving Go. Varargs, active hooks, natives, __call
				// chains and metamethod continuations all take doCall below, so
				// their semantics are untouched.
				fn := vm.stack[frame.base+a]
				if cl := fn.AsClosure(); cl != nil && !cl.Proto.IsVarArg && vm.hookMask == 0 {
					// Depth accounting is identical to vm.call: check before the
					// frame is pushed so the limit, the "stack overflow" vs
					// "C stack overflow" wording and its catchability by pcall
					// are unchanged.
					vm.checkCallDepth()
					calleeProto := cl.Proto
					var nArgs int
					if b == 0 {
						nArgs = vm.top - (frame.base + a + 1)
					} else {
						nArgs = b - 1
					}
					// The callee's registers start where the caller's end, exactly
					// as on the doCall path (which restores vm.top to the caller's
					// frame top before vm.call places the new frame at vm.top).
					newBase := frame.base + proto.MaxStack
					vm.ensureStack(newBase + calleeProto.MaxStack + stackSafetyMargin)
					numParams := calleeProto.NumParams
					nCopy := nArgs
					if nCopy > numParams {
						nCopy = numParams
					}
					if nCopy < 0 {
						nCopy = 0
					}
					// Copy arguments caller-registers -> callee-registers directly.
					// An open call (b == 0) can leave arguments above the caller's
					// frame top, so the source and destination ranges may overlap;
					// copy() has memmove semantics, so that is safe.
					params := vm.stack[newBase : newBase+numParams]
					if nCopy == 1 {
						params[0] = vm.stack[frame.base+a+1]
					} else {
						copy(params[:nCopy], vm.stack[frame.base+a+1:])
					}
					for i := nCopy; i < len(params); i++ {
						params[i] = Value{}
					}
					vm.pushFrame().enterLua(cl, newBase, &vm.pending)
					vm.top = newBase + calleeProto.MaxStack
					proto = calleeProto
					code = proto.Code
					consts = cl.ConstValues()
					continue mainLoop
				}
				if err := vm.doCall(frame, a, b, c); err != nil {
					return nil, err
				}

			case compiler.OP_TAILCALL:
				if vm.needsPoll() {
					if err := vm.CheckInterrupt(); err != nil {
						return nil, err
					}
					// The check may have run finalizers.
					frame = &vm.callStack[len(vm.callStack)-1]
				}
				a, b, _ := inst.A(), inst.B(), inst.C()
				// Save proto/PC before tail call rewrites the frame, so we can
				// produce a good error message if the callee turns out to be
				// non-callable.
				tailProto := proto
				tailPC := frame.pc - 1 // PC of the TAILCALL instruction
				// Tail call optimization - reuse current frame
				fn := vm.stack[frame.base+a]

				// Collect arguments. args lives only within this handler (consumed
				// by frame setup or the native tail-call path), so a stack-local
				// buffer for the small-arg-count case avoids a per-tailcall heap
				// allocation. The __call dispatch loop reassigns args to a heap
				// slice before re-entering, so this buffer is not aliased there.
				var tailArgBuf [8]Value
				var args []Value
				var nTailArgs int
				if b == 0 {
					nTailArgs = vm.top - (frame.base + a + 1)
				} else {
					nTailArgs = b - 1
				}
				var borrowed []Value // see doCall
				if nTailArgs <= len(tailArgBuf) {
					args = tailArgBuf[:nTailArgs]
				} else if fn.IsNativeFunc() {
					borrowed = vm.borrowArgs(nTailArgs)
					args = borrowed
				} else {
					args = make([]Value, nTailArgs)
				}
				if b == 0 {
					copy(args, vm.stack[frame.base+a+1:vm.top])
				} else {
					copy(args, vm.stack[frame.base+a+1:frame.base+a+b])
				}

				// Close upvalues
				vm.closeUpvalues(frame.base)

				// Dispatch loop for __call support
				callChainDepth := 0
				// Extra arguments added by __call on the way to the target. As
				// in luaD_pretailcall, a Lua target reuses this frame and keeps
				// the count it was entered with (CIST_CCMT is not rewritten);
				// a native target gets a fresh frame holding only this count.
				callExtraArgs := 0
				for {
					if fn.IsFunction() {
						closure := fn.AsClosure()
						// Reuse the frame
						frame.closure = closure
						frame.pc = 0
						frame.isTailCall = true
						frame.argc = UseVMTop // Lua frame: use vm.top for ArgCount
						proto := closure.Proto

						// The reused frame's register window now belongs to the
						// callee, which may be wider than the caller's. Grow the
						// stack for it and re-mark vm.top before anything writes a
						// register, exactly as vm.call and the OP_CALL fast path do
						// for a fresh frame (reference luaD_pretailcall does both:
						// checkstackp, then ci->top.p = func + 1 + fsize). Left at
						// the caller's smaller window, vm.top sits in the middle of
						// the callee's live registers, and everything that builds a
						// frame there — a metamethod, a coercion, a nested call —
						// overwrites them.
						vm.ensureStack(frame.base + proto.MaxStack + stackSafetyMargin)
						vm.top = frame.base + proto.MaxStack

						// Set up parameters
						numParams := proto.NumParams
						numArgs := len(args)

						if proto.IsVarArg {
							for i := 0; i < numParams && i < numArgs; i++ {
								vm.stack[frame.base+i] = args[i]
							}
							for i := numArgs; i < numParams; i++ {
								vm.stack[frame.base+i] = Nil
							}
							if numArgs > numParams {
								frame.varargs = make([]Value, numArgs-numParams)
								copy(frame.varargs, args[numParams:])
							} else {
								frame.varargs = nil
							}
							// Lua 5.5: vararg-table slot at NumParams (table for a
							// named vararg, hidden nil for a plain "...").
							if proto.HasNamedVarArg {
								vm.stack[frame.base+proto.VarArgReg] = vm.createVarArgTable(frame.varargs, len(frame.varargs))
							} else if proto.HasVarArgSlot {
								vm.stack[frame.base+numParams] = Nil
							}
						} else {
							for i := 0; i < numParams && i < numArgs; i++ {
								vm.stack[frame.base+i] = args[i]
							}
							for i := numArgs; i < numParams; i++ {
								vm.stack[frame.base+i] = Nil
							}
							// A non-vararg callee has no varargs of its own, and
							// the frame it took over may have had some. Reference
							// keeps this in the prototype, which the reused
							// CallInfo picks up along with the closure; here it is
							// frame state, so it has to be cleared, or
							// debug.getlocal(level, -n) reports the dead caller's
							// extra arguments — and setlocal writes into them.
							frame.varargs = nil
						}

						// A tail call reuses the frame in place, so the frame's
						// register window just changed size. When it shrinks, the
						// registers between the new top and the old one are dead,
						// nothing will overwrite them, and for an in-loop frame
						// (one pushed by the OP_CALL fast path) the return-time
						// clear in popInLoopFrame is bounded by whichever proto is
						// running *then* — this one — so it would never reach
						// them. The recursive path needs no such clear here
						// because vm.call captured the entry proto and always
						// clears that full original window on return. Clearing the
						// abandoned tail as it is abandoned keeps popInLoopFrame's
						// bound a true union of the recursive path's two clears,
						// and composes over a chain of tail calls. (Growth needs
						// nothing: popInLoopFrame's bound is the current proto, so
						// it already covers a widened window.) Here proto is the
						// tail-call target's, tailProto the one the frame was
						// running when it reached this instruction.
						if len(vm.callStack) > entryDepth && proto.MaxStack < tailProto.MaxStack {
							deadFrom := frame.base + proto.MaxStack
							deadTo := frame.base + tailProto.MaxStack
							if deadTo > len(vm.stack) {
								deadTo = len(vm.stack)
							}
							for i := deadFrom; i < deadTo; i++ {
								vm.stack[i] = Nil
							}
						}

						// Set transfer info for the tail call target so call hooks
						// see the correct arguments via ftransfer/ntransfer.
						frame.ftransfer = 1
						frame.ntransfer = int32(min(numArgs, numParams))

						// Fire tail call hook AFTER frame is updated with new closure
						// and parameters are on the stack, so debug.getinfo and
						// debug.getlocal see the target function and its arguments.
						vm.fireTailCallHook()
						break // Continue outer loop (instruction loop)
					} else if fn.IsNativeFunc() {
						// Native function tail call - can't truly optimize, just call.
						// We must push a proper native frame so that stack-walking
						// functions (e.g. error()'s GetSourceLocation) can correctly
						// skip this frame, matching Lua 5.4's C-function tail call
						// behavior where the C frame exists on the call stack.
						//
						// Place the native frame at the call's function register,
						// where a non-tail call puts it. That leaves the caller's
						// locals below it intact, and it does not stack a second
						// copy of a variable argument list on top of the one
						// already there, so the stack limit counts it once.
						nf := fn.AsNativeFunc()
						nativeBase := frame.base + a
						vm.ensureStack(nativeBase + 1 + len(args) + 4)
						vm.stack[nativeBase] = fn
						for i, arg := range args {
							vm.stack[nativeBase+1+i] = arg
						}
						// Clear slots beyond arguments
						clearStart := nativeBase + 1 + len(args)
						clearEnd := clearStart + 4
						if clearEnd > len(vm.stack) {
							clearEnd = len(vm.stack)
						}
						for i := clearStart; i < clearEnd; i++ {
							vm.stack[i] = Nil
						}
						// Advance vm.top past the native frame's arguments so nested
						// calls (e.g. ProtectedCall inside pcall) allocate frames
						// that don't overlap with the native frame's stack region.
						savedTop := vm.top
						vm.top = nativeBase + 1 + len(args)
						// Push native call frame
						nativeFrame := callFrame{
							base:      nativeBase,
							argc:      int32(len(args)),
							native:    fn.ptr.(*nativeFuncBox),
							ftransfer: 1,
							ntransfer: int32(len(args)),
							callHint:  callHint{extraArgs: int32(callExtraArgs)},
						}
						vm.callStack = append(vm.callStack, nativeFrame)
						// The native gets an ordinary pair of call/return hook
						// events: reference reaches it through precallC, the same
						// way a non-tail call does. Only the *Lua* frame it
						// replaces is skipped, and that frame retires below.
						vm.fireCallHook()
						// The native overwrites its own argument slots with its
						// results, so the return hook's view of them has to be
						// captured first. Only a return hook ever reads it.
						var savedArgs []Value
						if vm.hookMask&HookMaskReturn != 0 {
							savedArgs = make([]Value, len(args))
							copy(savedArgs, vm.stack[nativeBase+1:nativeBase+1+len(args)])
						}
						nResults := nf(vm)
						// Re-check the mask: the native itself may have installed
						// a hook — debug.sethook is reached exactly this way.
						hooked := vm.hookMask&HookMaskReturn != 0
						var results []Value
						if hooked || nResults > len(vm.retBuf) {
							// Slow path — the return hooks below run arbitrary
							// Lua, and any function returning a value from inside
							// one leaves through OP_RETURN, which writes
							// vm.retBuf. Give the results a buffer of their own,
							// as doCall's hook-active path does, so a hook cannot
							// overwrite them; the allocation is acceptable here
							// for the same reason it is there.
							results = make([]Value, nResults)
							copy(results, vm.stack[nativeBase:nativeBase+nResults])
						} else {
							copy(vm.retBuf[:nResults], vm.stack[nativeBase:nativeBase+nResults])
							results = vm.retBuf[:nResults]
						}
						if hooked {
							if savedArgs == nil {
								savedArgs = args
							}
							vm.fireNativeReturnHook(savedArgs, results)
						}
						if borrowed != nil {
							vm.returnArgs(borrowed)
						}
						vm.callStack = vm.callStack[:len(vm.callStack)-1]
						vm.top = savedTop
						// The tail-calling Lua frame retires here, so its own
						// return hook fires now: reference finishes it with
						// luaD_poscall once the C function has returned. Without
						// this the "call" event for the tail-calling function has
						// no matching "return", and a hook that counts depth
						// drifts by one per native tail call.
						if hooked {
							lf := &vm.callStack[len(vm.callStack)-1]
							lf.ftransfer = 0
							lf.ntransfer = int32(nResults)
							vm.fireReturnHook()
						}
						if vm.hookMask != 0 {
							// A hook re-enters the VM and can reallocate the call
							// stack, so the cached frame pointer is stale.
							frame = &vm.callStack[len(vm.callStack)-1]
						}
						// If the tail-calling frame is an in-loop frame (pushed by
						// the OP_CALL fast path), the native call's results are
						// this frame's results: pop it and resume the caller here
						// instead of returning them to a vm.call that no longer
						// exists on the Go stack.
						if len(vm.callStack) > entryDepth {
							vm.popInLoopFrame(results)
							frame = &vm.callStack[len(vm.callStack)-1]
							proto = frame.closure.Proto
							code = proto.Code
							consts = frame.closure.ConstValues()
							continue mainLoop
						}
						if nResults == 0 {
							return nil, nil
						}
						return results, nil
					} else {
						// Check for __call metamethod
						op := MetaCall
						mm := vm.getMetafield(fn, op)
						if !mm.IsNil() {
							callChainDepth++
							if callChainDepth > MaxCallChainDepth {
								return nil, vm.runtimeError("'__call' chain too long")
							}
							// Create new args with self (fn) prepended
							newArgs := make([]Value, len(args)+1)
							newArgs[0] = fn
							copy(newArgs[1:], args)
							args = newArgs
							fn = mm
							callExtraArgs++ // Each __call adds one extra argument
							continue        // Retry dispatch with metamethod
						}
						vi := ""
						name, what := regObjName(tailProto, tailPC, a)
						// Guard on 'what' as varInfo does: "" is a valid name.
						if what != "" {
							vi = fmt.Sprintf(" (%s '%s')", what, name)
						}
						return nil, vm.runtimeError("attempt to call a %s value%s", vm.ObjTypeName(fn), vi)
					}
				}
				if fn.IsFunction() {
					// Tailcall replaced the closure; refresh proto/code/consts
					proto = frame.closure.Proto
					code = proto.Code
					consts = frame.closure.ConstValues()
					continue mainLoop
				}

			case compiler.OP_RETURN, compiler.OP_RETURN0, compiler.OP_RETURN1:
				a := inst.A()
				var nret int
				switch op {
				case compiler.OP_RETURN0:
				case compiler.OP_RETURN1:
					nret = 1
				default:
					nret = inst.B() - 1
					if nret < 0 {
						nret = vm.top - (frame.base + a)
					}
				}
				// The results can be handed over straight from the registers:
				// closing upvalues only reads those.
				results := vm.stack[frame.base+a : frame.base+a+nret]
				vm.closeOpenUpvalues(frame.base)
				if hooked || vm.tbcPending(frame.base) {
					// __close metamethods and the return hook run Lua code, which
					// can write both the registers and vm.retBuf, so save the
					// results first. Lua 5.4 runs __close before the return hook
					// for the function itself.
					results = slices.Clone(results)
					vm.closeUpvalues(frame.base)
					// Both may also have grown (reallocated) the call stack.
					frame = &vm.callStack[len(vm.callStack)-1]
					// rethook computes ftransfer as (first result - func), and
					// with no results the first result is R[A].
					frame.ftransfer = int32(a + 1)
					frame.ntransfer = int32(nret)
					vm.fireReturnHook()
				}

				// In-loop frame (pushed by the OP_CALL fast path): pop it and
				// store the results into the caller's registers without
				// unwinding to Go.
				if len(vm.callStack) > entryDepth {
					vm.popInLoopFrame(results)
					frame = &vm.callStack[len(vm.callStack)-1]
					proto = frame.closure.Proto
					code = proto.Code
					consts = frame.closure.ConstValues()
					continue mainLoop
				}

				// Without results there is nothing to hand over: an empty slice
				// of vm.retBuf would let a Go caller append into it.
				if nret == 0 {
					return nil, nil
				}
				// vm.call clears the registers, so the results move out of them.
				if nret <= len(vm.retBuf) {
					copy(vm.retBuf[:nret], results)
					return vm.retBuf[:nret], nil
				}
				return slices.Clone(results), nil

			case compiler.OP_FORLOOP:
				a, bx := inst.A(), inst.Bx()
				// Lua 5.5 layout: R[A] = counter (int) or limit (float),
				// R[A+1] = step, R[A+2] = control variable (visible i).
				count, step, control := &regs[a], &regs[a+1], &regs[a+2]
				if step.typ == typeInt {
					// Integer for loop: counter-based (Lua 5.5 semantics).
					// R[A] is the remaining iterations counter, decremented each loop.
					// Use uint64 arithmetic: when the total iteration count exceeds
					// MaxInt64, the counter is stored as a negative int64 but must
					// be treated as unsigned for correct wrap-around behavior.
					ucounter := uint64(count.AsInt())
					if ucounter == 0 {
						continue
					}
					count.setInt(int64(ucounter - 1))
					control.setInt(control.AsInt() + step.ival())
				} else {
					// Float for loop
					idx, limit, step := control.AsFloat(), count.AsFloat(), step.AsFloat()
					idx += step
					if step >= 0 {
						if !(idx <= limit) {
							continue
						}
					} else if !(idx >= limit) {
						continue
					}
					control.setFloatBits(math.Float64bits(idx))
				}
				if vm.needsPoll() {
					if err := vm.CheckInterrupt(); err != nil {
						return nil, err
					}
					// The check may have run finalizers.
					vm.callStack[len(vm.callStack)-1].pc = pc - bx - 1
					continue mainLoop
				}
				pc -= bx + 1
				continue

			case compiler.OP_FORPREP:
				a, bx := inst.A(), inst.Bx()
				// R[A] = init, R[A+1] = limit, R[A+2] = step
				init := vm.stack[frame.base+a]
				limit := vm.stack[frame.base+a+1]
				step := vm.stack[frame.base+a+2]

				// Coerce string operands to numbers.
				// Lua 5.4: if init or step was a string, force float mode
				// (string limit alone does not force float).
				initWasString := init.IsString()
				stepWasString := step.IsString()
				if init.IsString() {
					if nv, ok := StringToNumericValue(init.AsString()); ok {
						init = nv
					}
				}
				if limit.IsString() {
					if nv, ok := StringToNumericValue(limit.AsString()); ok {
						limit = nv
					}
				}
				if step.IsString() {
					if nv, ok := StringToNumericValue(step.AsString()); ok {
						step = nv
					}
				}

				// Lua 5.4: if init and step are integer TYPE (not just convertible),
				// use integer mode. Float values like 1.0 use float mode.
				// However, if init or step was originally a string, force float mode
				// even if the string converted to an integer.
				if init.IsInt() && step.IsInt() && !initWasString && !stepWasString {
					initI := init.AsInt()
					stepI := step.AsInt()
					if stepI == 0 {
						return nil, vm.runtimeError("'for' step is zero")
					}
					// Try to convert limit to integer
					limitI, limitIsInt := limit.ToInt()
					if !limitIsInt && limit.IsNumber() {
						// Float limit: convert using floor (step>0) or ceil (step<0)
						limitF := limit.AsFloat()
						if math.IsInf(limitF, 1) {
							// +Inf: step>0 → use MaxInt64; step<0 → skip
							if stepI < 0 {
								frame.pc += bx + 1
								break
							}
							limitI = math.MaxInt64
							limitIsInt = true
						} else if math.IsInf(limitF, -1) {
							// -Inf: step>0 → skip; step<0 → use MinInt64
							if stepI > 0 {
								frame.pc += bx + 1
								break
							}
							limitI = math.MinInt64
							limitIsInt = true
						} else if math.IsNaN(limitF) {
							// NaN limit with integer init/step: Lua 5.4's
							// luaV_forlimit treats NaN as "smaller than min int"
							// (since 0 < NaN is false). So limit = MinInt64.
							// For positive step: stopnow = true → skip loop.
							// For negative step: stopnow = false → enter loop
							// with limit = MinInt64 (always >= comparison true).
							if stepI >= 0 {
								// Positive step: skip loop
								frame.pc += bx + 1
								break
							}
							// Negative step: enter loop with limit = MinInt64
							limitI = math.MinInt64
							limitIsInt = true
						} else if stepI > 0 {
							fl := math.Floor(limitF)
							if fl < float64(math.MinInt64) {
								// Limit too negative, loop never runs
								frame.pc += bx + 1
								break
							} else if fl >= float64(math.MaxInt64) {
								// >= not >: float64(math.MaxInt64) rounds up to 2^63,
								// so fl == 2^63 must clamp here. Otherwise int64(fl)
								// below overflows to MinInt64 and skips the loop.
								limitI = math.MaxInt64
							} else {
								limitI = int64(fl)
							}
							limitIsInt = true
						} else {
							cl := math.Ceil(limitF)
							if cl >= float64(math.MaxInt64) {
								// >= not >: float64(math.MaxInt64) rounds up to 2^63,
								// so cl == 2^63 must take this branch — with a
								// negative step a limit of +2^63 means the loop
								// never runs.
								frame.pc += bx + 1
								break
							} else if cl < float64(math.MinInt64) {
								limitI = math.MinInt64
							} else {
								limitI = int64(cl)
							}
							limitIsInt = true
						}
					} else if !limitIsInt {
						return nil, vm.runtimeError("bad 'for' limit (number expected, got %s)", vm.ObjTypeName(limit))
					}

					// Integer for loop: counter-based (Lua 5.5 layout).
					// After prep: R[A] = remaining iterations counter,
					// R[A+1] = step, R[A+2] = control variable (visible i).
					shouldSkip := false
					if stepI >= 0 {
						if initI > limitI {
							shouldSkip = true
						}
					} else {
						if initI < limitI {
							shouldSkip = true
						}
					}
					if shouldSkip {
						frame.pc += bx + 1
					} else {
						// Compute counter using unsigned division to avoid overflow.
						// Lua 5.5 uses: (uint64)(limit - init) / (uint64)(step)
						var counter int64
						if stepI > 0 {
							counter = int64(uint64(limitI-initI) / uint64(stepI))
						} else {
							counter = int64(uint64(initI-limitI) / uint64(-stepI))
						}
						vm.stack[frame.base+a] = NewInt(counter)
						vm.stack[frame.base+a+1] = NewInt(stepI)
						vm.stack[frame.base+a+2] = NewInt(initI)
					}
				} else {
					// Float for loop — validate in Lua 5.4 order: limit, step, initial
					limitF, ok2 := limit.ToNumber()
					stepF, ok3 := step.ToNumber()
					initF, ok1 := init.ToNumber()
					if !ok2 {
						return nil, vm.runtimeError("bad 'for' limit (number expected, got %s)", vm.ObjTypeName(limit))
					}
					if !ok3 {
						return nil, vm.runtimeError("bad 'for' step (number expected, got %s)", vm.ObjTypeName(step))
					}
					if !ok1 {
						return nil, vm.runtimeError("bad 'for' initial value (number expected, got %s)", vm.ObjTypeName(init))
					}
					if stepF == 0 {
						return nil, vm.runtimeError("'for' step is zero")
					}
					// Use C-style float comparison semantics: NaN comparisons
					// return false, so "should we skip?" checks fail and the
					// loop enters. This matches Lua 5.4's luai_numlt behavior.
					skip := false
					if stepF >= 0 {
						if initF > limitF {
							skip = true
						}
					} else {
						if initF < limitF {
							skip = true
						}
					}
					if skip {
						frame.pc += bx + 1
					} else {
						// Lua 5.5 layout: R[A] = limit, R[A+1] = step,
						// R[A+2] = control variable (visible i).
						vm.stack[frame.base+a] = NewFloat(limitF)
						vm.stack[frame.base+a+1] = NewFloat(stepF)
						vm.stack[frame.base+a+2] = NewFloat(initF)
					}
				}

			case compiler.OP_TFORPREP:
				a, bx := inst.A(), inst.Bx()
				// Lua 5.5: the explist left base+a+2 = control init and
				// base+a+3 = closing variable. Swap them so the closing value lands
				// in the internal slot at base+a+2 and the control value lands at
				// base+a+3 (the user's first loop variable). Then mark base+a+2 as
				// to-be-closed (this folds in what 5.4 did with a separate OP_TBC).
				ctrlInit := vm.stack[frame.base+a+2]
				vm.stack[frame.base+a+2] = vm.stack[frame.base+a+3]
				vm.stack[frame.base+a+3] = ctrlInit
				closeVal := vm.stack[frame.base+a+2]
				// Validate: nil and false are always OK; otherwise must have __close.
				if !closeVal.IsNil() && !(closeVal.IsBool() && !closeVal.AsBool()) {
					needErr := false
					if closeVal.IsTable() {
						mt := closeVal.AsTable().Metatable()
						if mt == nil {
							mt = vm.GetTypeMeta(closeVal)
						}
						if mt == nil || mt.Get(metaClose).IsNil() {
							needErr = true
						}
					} else if ud := closeVal.AsUserdata(); ud != nil {
						mt := ud.Metatable()
						if mt == nil || mt.Get(metaClose).IsNil() {
							needErr = true
						}
					} else {
						typeMT := vm.GetTypeMeta(closeVal)
						if typeMT == nil || typeMT.Get(metaClose).IsNil() {
							needErr = true
						}
					}
					if needErr {
						varName := tbcVarName(frame.closure.Proto, a+2, frame.pc)
						return nil, vm.runtimeError("variable '%s' got a non-closable value", varName)
					}
				}
				vm.tbcVars = append(vm.tbcVars, frame.base+a+2)
				frame.pc += bx
				// Reference jumps straight into TFORCALL without tracing it.
				vm.skipTForLoopHooks()

			case compiler.OP_TFORCALL:
				a, c := inst.A(), inst.C()
				// Lua 5.5 layout: R[A] = iterator function, R[A+1] = state,
				// R[A+2] = closing variable, R[A+3] = control variable (the user's
				// first loop variable). The iterator results land at R[A+3]... so
				// the first return directly becomes the new control variable.
				fn := vm.stack[frame.base+a]
				state := vm.stack[frame.base+a+1]
				ctrl := vm.stack[frame.base+a+3]

				// Call iterator: fn(state, ctrl)
				var results []Value
				var err error
				if fn.IsFunction() {
					results, err = vm.call(fn.AsClosure(), []Value{state, ctrl})
				} else if fn.IsNativeFunc() {
					if vm.hookMask&(HookMaskCall|HookMaskReturn) != 0 {
						// The inline invocation below skips the hook machinery, so
						// a native iterator would report no call/return events at
						// all — reference lvm.c runs every iterator through
						// luaD_call. Stage the call above the loop variables
						// (reference stages it at R[A+3], reusing the dead control
						// variable) and dispatch it like a normal call.
						callBase := a + 4
						vm.ensureStack(frame.base + callBase + 3 + c + stackSafetyMargin)
						vm.stack[frame.base+callBase] = fn
						vm.stack[frame.base+callBase+1] = state
						vm.stack[frame.base+callBase+2] = ctrl
						if err := vm.doCall(frame, callBase, 3, c+1); err != nil {
							return nil, err
						}
						// The call (and its hooks) may have grown the call stack.
						frame = &vm.callStack[len(vm.callStack)-1]
						// Move the results down onto the loop variables at R[A+3].
						for i := 0; i < c; i++ {
							vm.stack[frame.base+a+3+i] = vm.stack[frame.base+callBase+i]
						}
						vm.tforCallReturned(frame)
						break
					}
					// Set up stack for native call at R[A+4] so results land there
					nativeBase := frame.base + a + 4
					vm.stack[nativeBase] = fn
					vm.stack[nativeBase+1] = state
					vm.stack[nativeBase+2] = ctrl

					// Push temporary call frame for native function
					// (the iterator is always called with state and ctrl)
					box := fn.ptr.(*nativeFuncBox)
					nativeFrame := vm.pushFrame()
					nativeFrame.enterNative(box, nativeBase, 2, callHint{})
					nativeFrame.ftransfer, nativeFrame.ntransfer = 0, 0

					oldTop := vm.top
					vm.top = nativeBase + 3

					nResults := box.fn(vm)

					// Pop native frame and restore top
					vm.callStack = vm.callStack[:len(vm.callStack)-1]
					vm.top = oldTop

					// The iterator may have grown the stack and the call stack.
					frame = &vm.callStack[len(vm.callStack)-1]
					// Move the results down onto the loop variables at R[A+3].
					vars := vm.stack[nativeBase-1 : nativeBase-1+c]
					n := copy(vars, vm.stack[nativeBase:nativeBase+nResults])
					for i := n; i < c; i++ {
						vars[i] = Nil
					}
					vm.tforCallReturned(frame)
					break
				} else if callMM := vm.getMetafield(fn, MetaCall); !callMM.IsNil() {
					// Any value with a __call metamethod (table, userdata, or a
					// type metatable for strings, numbers, threads, ...) is a
					// callable iterator: call __call(self, state, ctrl).
					//
					// Walk the rest of the __call chain first: when it ends at a
					// value that is not callable, report that value with the
					// for-iterator context, as reference luaD_tryfuncTM does via
					// funcnamefromcode. A chain that is merely too long is left
					// to ProtectedCall, which raises its own error.
					for cur, depth := callMM, 1; depth <= MaxCallChainDepth && !cur.IsFunction() && !cur.IsNativeFunc(); depth++ {
						next := vm.getMetafield(cur, MetaCall)
						if next.IsNil() {
							return nil, vm.runtimeError("attempt to call a %s value (for iterator 'for iterator')", vm.ObjTypeName(cur))
						}
						cur = next
					}
					results, err = vm.protectedCall(callMM, []Value{fn, state, ctrl})
					if err != nil {
						return nil, err
					}
				} else {
					return nil, vm.runtimeError("attempt to call a %s value (for iterator 'for iterator')", vm.ObjTypeName(fn))
				}
				if err != nil {
					return nil, err
				}
				// The iterator ran Lua code, which may have reallocated the call stack.
				frame = &vm.callStack[len(vm.callStack)-1]

				// Store results at R[A+3], ..., R[A+2+C] (the loop variables).
				for i := 0; i < c && i < len(results); i++ {
					vm.stack[frame.base+a+3+i] = results[i]
				}
				for i := len(results); i < c; i++ {
					vm.stack[frame.base+a+3+i] = Nil
				}
				vm.tforCallReturned(frame)

			case compiler.OP_TFORLOOP:
				// Lua 5.5: the control variable is the first loop variable at R[A+3].
				// If it is not nil, continue the loop (no copy-back needed — the
				// iterator results already populated R[A+3]...).
				// Note: bx+1 accounts for pre-increment of the pc.
				if !regs[inst.A()+3].IsNil() {
					target := pc - inst.Bx() - 1
					if vm.needsPoll() {
						if err := vm.CheckInterrupt(); err != nil {
							return nil, err
						}
						// The check may have run finalizers.
						vm.callStack[len(vm.callStack)-1].pc = target
						continue mainLoop
					}
					pc = target
				}
				continue

			case compiler.OP_SETLIST:
				a := inst.A()
				// IvABC format: extract vB (count) and vC (offset)
				vB := inst.VB()
				vC := inst.VC()
				k := inst.K()

				tbl := vm.stack[frame.base+a].AsTable()
				if tbl == nil {
					return nil, vm.runtimeError("attempt to index a non-table value")
				}

				n := vB
				if n == 0 {
					n = vm.top - (frame.base + a + 1)
					// Restore vm.top to the frame's proper level now that the open
					// call's result count has been consumed. Leaving it lowered would
					// make a later metamethod or coercion dispatch (which places its
					// callee frame at vm.top) overlap live caller registers.
					vm.top = frame.base + proto.MaxStack
				}

				offset := vC
				if k != 0 {
					// Extra arg contains offset
					extra := code[frame.pc]
					frame.pc++
					offset = extra.Ax()
				} else if offset == 0 {
					// The first index is 1-based, so a plain 0 is free: it names
					// the one index past what the field can hold. Reference's
					// single-word form reaches exactly that far (its vC counts the
					// elements already stored, not the next index), so this is
					// what such an instruction undumps to.
					offset = compiler.MaxArgVC + 1
				}

				// offset is the starting index (1-based for first batch)
				// Indices set are: offset, offset+1, ..., offset+n-1
				// Fast path: OP_SETLIST always follows OP_NEWTABLE, so table is always *Table.
				// Write directly into the array part including nils so that table
				// constructors like {nil, "a"} produce a correctly-sized array.
				if ct, ok := tbl.(*Table); ok {
					needed := offset + n - 1 // last 1-based index
					if old := len(ct.array); needed > old {
						// Use the capacity NEWTABLE preallocated, and grow
						// geometrically past it: the size hint is clamped to
						// maxTablePrealloc, and growing to exactly needed would
						// copy the whole array once per SETLIST batch, making a
						// large constructor quadratic.
						if needed > cap(ct.array) {
							ct.array = slices.Grow(ct.array, needed-old)
						}
						ct.array = ct.array[:needed]
						clear(ct.array[old:])
					}
					for i := 0; i < n; i++ {
						idx := offset + i
						ct.array[idx-1] = vm.stack[frame.base+a+1+i]
						// OP_SETLIST writes array slots directly; clear any stale integer
						// hash entry for the same index (from earlier keyed fields in the
						// same constructor) so later shrink/lookup cannot expose old values.
						ct.setIntHash(int64(idx), Nil)
					}
					// Do not rehash hash keys into array here. In mixed constructors
					// like {"a", false, [3] = {}, [4] = {}}, Lua 5.4 keeps explicit
					// keyed entries from the hash part from influencing the constructor's
					// list border selection.
				} else {
					for i := 0; i < n; i++ {
						if err := tbl.Set(NewInt(int64(offset+i)), vm.stack[frame.base+a+1+i]); err != nil {
							return nil, err
						}
					}
				}

			case compiler.OP_CLOSURE:
				regs[inst.A()] = NewFunction(vm.makeClosure(frame, proto.Protos[inst.Bx()]))
				continue

			case compiler.OP_VARARG:
				a, c := inst.A(), inst.C()
				// Copy varargs to R[A], ..., R[A+C-2]
				// If C=0, copy all varargs and set top

				// Lua 5.5: when a named vararg table exists, read from the table
				// so that modifications to the named vararg are visible via ...
				if proto.HasNamedVarArg {
					vatab := vm.stack[frame.base+proto.VarArgReg].AsTable()
					nField := vatab.Get(NewString("n"))
					if !nField.IsInt() || nField.AsInt() < 0 || nField.AsInt() > int64(math.MaxInt32/2) {
						return nil, vm.runtimeError("vararg table has no proper 'n'")
					}
					nVararg := int(nField.AsInt())

					numWanted := c - 1
					if c == 0 {
						numWanted = nVararg
						vm.top = frame.base + a + numWanted
					}

					if needed := frame.base + a + numWanted; needed > len(vm.stack) {
						vm.ensureStack(needed)
					}

					for i := 0; i < numWanted; i++ {
						if i < nVararg {
							vm.stack[frame.base+a+i] = vatab.Get(NewInt(int64(i + 1)))
						} else {
							vm.stack[frame.base+a+i] = Nil
						}
					}
				} else {
					numWanted := c - 1
					if c == 0 {
						numWanted = len(frame.varargs)
						vm.top = frame.base + a + numWanted
					}

					// Ensure the stack can hold all vararg values.
					if needed := frame.base + a + numWanted; needed > len(vm.stack) {
						vm.ensureStack(needed)
					}

					if numWanted > 0 {
						dst := vm.stack[frame.base+a : frame.base+a+numWanted]
						n := copy(dst, frame.varargs)
						clear(dst[n:])
					}
				}

			case compiler.OP_GETVARG:
				// R[A] := R[B][R[C]], where R[B] is a named vararg parameter that
				// was never given a table: the extra arguments stayed hidden, so
				// the read goes to them directly (ltm.c luaT_getvararg). Only an
				// integral key in range and the key "n" name anything; everything
				// else — including a string that merely looks like a number, since
				// the reference conversion does not coerce strings — is nil.
				a, c := inst.A(), inst.C()
				key := vm.stack[frame.base+c]
				result := Nil
				if !key.IsString() {
					if n, ok := key.ToInt(); ok && n >= 1 && n <= int64(len(frame.varargs)) {
						result = frame.varargs[n-1]
					}
				} else if key.AsString() == "n" {
					result = NewInt(int64(len(frame.varargs)))
				}
				vm.stack[frame.base+a] = result

			case compiler.OP_ERRNNIL:
				// OP_ERRNNIL A Bx — raise error if R[A] ~= nil.
				// Bx encodes the constant index + 1 for the global name
				// (Bx == 0 means the name didn't fit).
				a, bx := inst.A(), inst.Bx()
				val := vm.stack[frame.base+a]
				if !val.IsNil() {
					name := "?"
					if bx > 0 {
						name = proto.Constants[bx-1].SVal
					}
					return nil, vm.runtimeError("global '%s' already defined", name)
				}

			case compiler.OP_VARARGPREP:
				// Handled during call setup

			case compiler.OP_EXTRAARG:
				// Used by other instructions, should not be executed directly

			default:
				return nil, fmt.Errorf("unimplemented opcode: %s", compiler.OpName(op))
			}
			continue mainLoop

		condJump:
			// A conditional instruction skips the next one unless cond matches
			// its k bit. The next one is a jump, so take it right away when that
			// needs no interrupt poll. Like reference's donextjump, that gives
			// the jump no hook events of its own.
			if cond != (inst.K() == 1) {
				pc++
			} else if uint(pc) < uint(len(code)) {
				if jmp := code[pc]; jmp.OpCode() == compiler.OP_JMP && jmp.SJ() >= 0 {
					pc += 1 + jmp.SJ()
				}
			}
		}
	}
}

// Helper methods

// traceInstruction fires the count and line hooks for the instruction at pc,
// about to run in the frame on top of the call stack.
func (vm *VM) traceInstruction(proto *compiler.Proto, pc int) {
	if vm.hookSkipNext {
		vm.hookSkipNext = false
		return
	}
	if vm.inHook {
		return
	}
	if pc != 0 || proto.Code[0].OpCode() != compiler.OP_VARARGPREP {
		vm.checkLineCountHooks(proto, pc)
		return
	}
	// In Lua 5.4, OP_VARARGPREP suppresses its own line hook and sets
	// L->oldpc = 1 so the next instruction fires. Only count hooks fire here.
	if vm.hookMask&HookMaskCount == 0 {
		return
	}
	vm.hookCounter--
	if vm.hookCounter <= 0 {
		vm.hookCounter = vm.hookCount
		line := 0
		if len(proto.Lines) > 0 {
			line = proto.Lines[0]
		}
		vm.fireHook(hookEventCount, line)
		// The hook's return left line tracking at VARARGPREP, which carries
		// the first statement's line. Like reference, which sets
		// L->oldpc = 1 after VARARGPREP, make the next instruction a new line.
		vm.lastHookLine = -1
		vm.lastHookPC = 0
	}
}

// skipUnless finishes a comparison that may have run a metamethod: like the
// condJump tail of execute, it skips the next instruction of the running frame
// unless res matches the k bit of inst.
func (vm *VM) skipUnless(res bool, inst compiler.Instruction) {
	if res != (inst.K() == 1) {
		vm.callStack[len(vm.callStack)-1].pc++
	}
}

// orderImmediate builds the operand an order-comparison-immediate instruction
// (OP_LTI/OP_LEI/OP_GTI/OP_GEI) compares against. The C field says whether the
// source wrote that constant as a float — lcode.c codeorder passes isSCnumber's
// 'isfloat' there. It is the same number either way, so the numeric comparison
// does not care, but an __lt or __le metamethod must see the subtype the source
// used. GoLua's own code generator only uses the immediate form for an integer
// constant and leaves C zero.
func orderImmediate(inst compiler.Instruction) Value {
	if inst.C() != 0 {
		return NewFloat(float64(inst.SB()))
	}
	return NewInt(int64(inst.SB()))
}

// mmbinkFlipped reports whether the instruction at pc is an OP_MMBINK whose k
// bit records commuted operands. pc is the index just past a *K arithmetic or
// bitwise instruction, which is where reference puts that follow-up; GoLua's
// own code generator emits no OP_MMBINK, so this is false for every locally
// compiled chunk.
func mmbinkFlipped(code []compiler.Instruction, pc int) bool {
	if pc >= len(code) {
		return false
	}
	next := code[pc]
	return next.OpCode() == compiler.OP_MMBINK && next.K() == 1
}

// createVarArgTable creates a table from a vararg slice with an `n` field,
// implementing Lua 5.5 named vararg parameters (§3.4.12).
func (vm *VM) createVarArgTable(varargs []Value, numVararg int) Value {
	t := NewTableWithSize(numVararg, 1)
	// Use EnsureArraySize + RawSetArray so leading/embedded nils don't
	// force values into the hash part. This mirrors table.pack semantics:
	// rawlen(args) reflects the packed count regardless of nil values.
	t.EnsureArraySize(numVararg)
	for i := 0; i < numVararg; i++ {
		t.RawSetArray(i+1, varargs[i])
	}
	// Set t.n = numVararg
	t.SetString("n", NewInt(int64(numVararg)))
	return NewTable(t)
}

// ensureStack grows the VM stack to hold at least n slots.
// Panics on stack overflow when limits are set. This panic is always caught
// by ProtectedCall's recover() — ensureStack is never called outside a
// protected boundary. The panic is the correct mechanism because it mirrors
// Lua's longjmp-based error propagation and avoids threading error returns
// through the entire instruction dispatch loop.
func (vm *VM) ensureStack(n int) {
	limit := vm.limits.MaxStackSlots
	if limit == 0 {
		limit = DefaultMaxStackSlots
	}
	if limit > 0 && n >= limit {
		panic(fmt.Sprintf("C stack overflow: %d slots exceeds limit %d",
			n, limit))
	}
	for len(vm.stack) <= n {
		// Double a small stack, so that a VM that needs little stays small.
		chunk := stackGrowChunk
		if size := len(vm.stack); size > 0 && size < chunk {
			chunk = size
		}
		vm.stack = append(vm.stack, make([]Value, chunk)...)
	}
}

// EnsureStack grows the stack so that index n is valid.
// Must be called from within a ProtectedCall boundary (i.e., from a
// NativeFunc). Panics on stack overflow, caught by ProtectedCall's recover.
func (vm *VM) EnsureStack(n int) {
	vm.ensureStack(n)
}

// CheckStack returns true if the stack can accommodate n slots without
// exceeding the configured limit. Does not modify the stack.
func (vm *VM) CheckStack(n int) bool {
	limit := vm.limits.MaxStackSlots
	if limit == 0 {
		limit = DefaultMaxStackSlots
	}
	return limit < 0 || n < limit
}

// popInLoopFrame pops the top call frame — one pushed by the OP_CALL fast
// path in execute() — and stores its results into the caller's registers,
// performing exactly the work the recursive path splits between the tail of
// vm.call (pop frame, restore vm.top, clear the callee's register window) and
// the tail of doCall (store/nil-pad results, clear the caller's dead
// registers). The pending OP_CALL's A and C operands are re-decoded from the
// caller's code — the caller's pc still points just past its CALL — so the
// frame needs no extra fields. results is only read; it may alias the callee's
// own registers or vm.retBuf, never the caller's registers. (The callee's lie
// above the caller's, so storing the results front to back is safe.)
func (vm *VM) popInLoopFrame(results []Value) {
	calleeIdx := len(vm.callStack) - 1
	callee, caller := &vm.callStack[calleeIdx], &vm.callStack[calleeIdx-1]
	calleeEnd := callee.base + callee.closure.Proto.MaxStack
	vm.callStack = vm.callStack[:calleeIdx]
	proto := caller.closure.Proto
	inst := proto.Code[caller.pc-1]
	dst := caller.base + inst.A()

	// vm.top returns to the caller's frame top, matching vm.call's
	// `vm.top = savedTop` (doCall parks vm.top there before dispatching).
	nWanted := inst.C() - 1
	if nWanted >= 0 {
		vm.top = caller.base + proto.MaxStack
	} else {
		// Variable results: vm.top marks the result count for the caller.
		nWanted = len(results)
		vm.top = dst + nWanted
	}
	if needed := dst + nWanted; needed > len(vm.stack) {
		vm.ensureStack(needed)
	}
	regs := vm.stack[dst:]
	if nWanted == 1 && len(results) > 0 {
		regs[0] = results[0]
	} else {
		n := copy(regs[:nWanted], results)
		for i := n; i < nWanted; i++ {
			regs[i] = Nil
		}
	}
	// Clear dead registers above the result area through the end of the
	// callee's register window — the union of the two clears the recursive
	// path performs. This is a GC-liveness contract (weak tables / __gc),
	// not removable overhead: Go's GC traces the whole stack slice, so stale
	// registers would pin otherwise-dead objects.
	end := min(calleeEnd-dst, len(regs))
	if nWanted < end {
		clear(regs[nWanted:end])
	}
	// If a debug hook was enabled while the callee ran (it cannot have been
	// active when the fast path was taken), reproduce rethook's "set 'oldpc'".
	if vm.hookMask != 0 {
		vm.hookReturnTo(caller)
	}
}

// doCall dispatches an OP_CALL instruction. It collects arguments from the
// stack, calls the target (closure, native, or __call metamethod), and stores
// the results back into the caller's registers. It returns only an error: the
// results are written directly into registers, so returning the result slice
// would force the stack-local result buffer to escape to the heap.
func (vm *VM) doCall(frame *callFrame, a, b, c int) error {
	fn := vm.stack[frame.base+a]

	// Collect arguments using a stack-allocated buffer for the common case
	// (≤8 args) to avoid a heap allocation per function call.
	var argBuf [8]Value
	var args []Value
	var nArgs int
	if b == 0 {
		nArgs = vm.top - (frame.base + a + 1)
	} else {
		nArgs = b - 1
	}
	// A native reads its arguments from the stack and is never handed this
	// slice, so a long one for a native is borrowed from the VM.
	// It is returned through its own variable: handing args back to the VM
	// would make argBuf escape to the heap on every call.
	var borrowed []Value
	if nArgs <= len(argBuf) {
		args = argBuf[:nArgs]
	} else if fn.IsNativeFunc() {
		borrowed = vm.borrowArgs(nArgs)
		args = borrowed
	} else {
		args = make([]Value, nArgs)
	}
	if b == 0 {
		copy(args, vm.stack[frame.base+a+1:vm.top])
	} else {
		copy(args, vm.stack[frame.base+a+1:frame.base+a+b])
	}

	// Restore vm.top to the calling frame's proper level. A previous CALL with
	// c=0 (variable results) may have lowered vm.top to indicate the result count.
	// We must restore it AFTER collecting b=0 args (which reads vm.top) but BEFORE
	// dispatching any calls, so that vm.call gets the correct base position and
	// native functions that call ProtectedCall won't overlap with caller registers.
	frameTop := frame.base + frame.closure.Proto.MaxStack
	vm.top = frameTop

	var results []Value
	var err error
	callChainDepth := 0
	extraArgs := 0

dispatch:
	if fn.IsFunction() {
		// vm.top is at frameTop, so vm.call will place the new frame right after
		// the calling frame's full register space. Args are copied into a slice
		// so they're safe regardless of where the new frame starts.
		vm.pending.extraArgs = int32(extraArgs)
		results, err = vm.call(fn.AsClosure(), args)
	} else if fn.IsNativeFunc() {
		// Set up for native function
		// Push a temporary call frame so vm.Base() works correctly for native functions.
		// We keep vm.top at its current value (past the calling Lua frame's registers)
		// so that if the native function calls back into Lua via ProtectedCall,
		// the new Lua frame won't overlap with the caller's register space.
		// ArgCount uses the stored argc instead of computing from vm.top.
		nativeBase := frame.base + a
		vm.pushFrame().enterNative(fn.ptr.(*nativeFuncBox), nativeBase, len(args), callHint{extraArgs: int32(extraArgs)})

		// Clear slots beyond the arguments to prevent stale data from affecting
		// optional argument checks (e.g., if !v.Get(3).IsNil())
		clearStart := nativeBase + 1 + len(args)
		clearEnd := clearStart + 4
		if clearEnd > len(vm.stack) {
			clearEnd = len(vm.stack)
		}
		for i := clearStart; i < clearEnd; i++ {
			vm.stack[i] = Nil
		}

		// Constrain vm.top for the native frame so getlocal only sees
		// actual arguments (matching Lua 5.4's L->top management).
		savedTop := vm.top
		vm.top = nativeBase + 1 + len(args)

		// Fire call hook for native function (after frame is pushed).
		// The call hook may mutate arguments via debug.setlocal.
		vm.fireCallHook()

		// Save arguments only if hooks are active — the savedArgs copy is
		// only needed when a return hook will fire (so it can see [args,
		// results] on the stack). When no hooks are active at entry, the
		// call hook didn't fire (gated by hookMask), so the `args` slice
		// captured before the call is still the authoritative pre-call
		// state and can be reused if the native enables hooks mid-call.
		hooksActiveBefore := vm.hookMask != 0
		var savedArgs []Value
		if hooksActiveBefore {
			savedArgs = make([]Value, len(args))
			copy(savedArgs, vm.stack[nativeBase+1:nativeBase+1+len(args)])
		}

		nResults := fn.AsNativeFunc()(vm)

		// Re-check hookMask: a native (e.g. debug.sethook) can enable hooks
		// mid-call, in which case the return hook must still fire.
		if vm.hookMask == 0 {
			// Fast path — no debug hooks. The native function wrote its
			// nResults return values into vm.stack[nativeBase..nativeBase+
			// nResults], and the caller's result registers begin at
			// nativeBase (== frame.base+a), so the results are already in
			// their final position: no buffer copy or relocation needed.
			// This keeps the result buffer off the heap entirely (the hot
			// path for any native-call-heavy Lua workload).
			vm.top = savedTop
			vm.callStack = vm.callStack[:len(vm.callStack)-1]

			nWanted := c - 1
			if c == 0 {
				nWanted = nResults
				vm.top = frame.base + a + nResults
			}
			if needed := frame.base + a + nWanted; needed > len(vm.stack) {
				vm.ensureStack(needed)
			}
			// Pad with Nil when the caller wants more results than produced.
			for i := nResults; i < nWanted; i++ {
				vm.stack[frame.base+a+i] = Nil
			}
			// Clear dead registers above the result area so Go's GC does not
			// retain values referenced only by stale temporaries.
			dead := vm.stack[:min(frameTop, len(vm.stack))]
			if first := frame.base + a + nWanted; first < len(dead) {
				clear(dead[first:])
			}
			if borrowed != nil {
				vm.returnArgs(borrowed)
			}
			return nil
		}

		// Slow path — debug hooks are active. Copy the results into a heap
		// buffer, because the return hook gets a stack laid out as
		// [args..., results...], which overwrites them. The
		// allocation is acceptable here: this path only runs under an active
		// debug hook.
		results = make([]Value, nResults)
		copy(results, vm.stack[nativeBase:nativeBase+nResults])

		if savedArgs == nil {
			// No hooks at entry → fireCallHook did nothing → args slice
			// still matches the pre-call stack state.
			savedArgs = args
		}

		// Fire return hook for native function before popping its frame. The
		// hook sees [args..., results...] and may change the results.
		vm.fireNativeReturnHook(savedArgs, results)
		if borrowed != nil {
			vm.returnArgs(borrowed)
		}
		vm.top = savedTop

		// Pop the native frame
		vm.callStack = vm.callStack[:len(vm.callStack)-1]
		vm.hookReturnTo(&vm.callStack[len(vm.callStack)-1])
	} else {
		// Check for __call metamethod
		mm := vm.getMetafield(fn, MetaCall)
		if mm.IsNil() {
			return vm.runtimeError("attempt to call a %s value%s", vm.ObjTypeName(fn), vm.varInfo(a))
		}

		callChainDepth++
		if callChainDepth > MaxCallChainDepth {
			return vm.runtimeError("'__call' chain too long")
		}

		// Build new args: prepend fn (self) so the call becomes mm(fn, args...)
		newArgs := make([]Value, len(args)+1)
		newArgs[0] = fn
		copy(newArgs[1:], args)

		// Recursively dispatch mm with newArgs so that __call chains of
		// arbitrary depth are resolved (mm may itself be a table with __call).
		// Write mm + newArgs into the stack so the callee sees them via Get.
		vm.ensureStack(frame.base + a + 1 + len(newArgs) + 4)
		vm.stack[frame.base+a] = mm
		for i, arg := range newArgs {
			vm.stack[frame.base+a+1+i] = arg
		}
		fn = mm
		args = newArgs
		extraArgs++ // Each __call adds one extra argument (the self/object)
		goto dispatch
	}

	if err != nil {
		return err
	}

	// Store results
	nWanted := c - 1
	if c == 0 {
		// Variable results - set top
		nWanted = len(results)
		vm.top = frame.base + a + nWanted
	}

	// Ensure the stack can hold all result slots before writing.
	if needed := frame.base + a + nWanted; needed > len(vm.stack) {
		vm.ensureStack(needed)
	}

	for i := 0; i < nWanted; i++ {
		if i < len(results) {
			vm.stack[frame.base+a+i] = results[i]
		} else {
			vm.stack[frame.base+a+i] = Nil
		}
	}

	// Clear dead registers above the result area up to the caller frame's
	// max stack. Function calls leave arguments and temporaries in registers
	// that Go's GC still traces (unlike C Lua where the GC only traces up
	// to L->top). Without this, weak table values and __gc tables referenced
	// only by dead temporaries are never collected.
	for i := frame.base + a + nWanted; i < frameTop && i < len(vm.stack); i++ {
		vm.stack[i] = Nil
	}

	return nil
}

// maxSpareArgs bounds the argument buffer a VM keeps between native calls.
const maxSpareArgs = 1 << 16

// borrowArgs returns a buffer for the n arguments of a native call. The buffer
// is detached from the VM until returnArgs, so a nested call gets its own, and
// one abandoned by an error is simply collected.
func (vm *VM) borrowArgs(n int) []Value {
	if buf := vm.spareArgs; cap(buf) >= n {
		vm.spareArgs = nil
		return buf[:n]
	}
	return make([]Value, n)
}

// returnArgs clears a borrowed buffer, so it retains nothing, and keeps it.
func (vm *VM) returnArgs(buf []Value) {
	if cap(buf) <= maxSpareArgs && cap(buf) > cap(vm.spareArgs) {
		clear(buf)
		vm.spareArgs = buf[:0]
	}
}

// ReleaseArgBuffer drops the argument buffer kept for reuse between native
// calls. The buffer can be large, so library code calls this before it parks
// the VM: to wait for another coroutine or, with no bound, for a channel.
func (vm *VM) ReleaseArgBuffer() { vm.spareArgs = nil }

// activeLocalCount returns how many local variables are live at pc, i.e. the
// compiler's nactvar at that point — the register an implicit final return
// would use.
func activeLocalCount(proto *compiler.Proto, pc int) int {
	n := 0
	for i := 0; i < len(proto.Locals) && proto.Locals[i].StartPC <= pc; i++ {
		if pc < proto.Locals[i].EndPC { // active at this PC
			n++
		}
	}
	return n
}

// localName returns the name of the local variable occupying register reg
// at the given pc, or "?" if not found. Mirrors Lua 5.4's luaF_getlocalname.
func localName(proto *compiler.Proto, reg int, pc int) string {
	n := reg + 1 // 1-based local number
	for i := 0; i < len(proto.Locals) && proto.Locals[i].StartPC <= pc; i++ {
		if pc < proto.Locals[i].EndPC { // active at this PC
			n--
			if n == 0 {
				return proto.Locals[i].Name
			}
		}
	}
	return "?"
}

// tbcVarName names the register of a to-be-closed variable for the
// "got a non-closable value" error. Like reference luaG_findlocal, a live
// register with no debug name (a stripped function) is "(temporary)".
func tbcVarName(proto *compiler.Proto, reg int, pc int) string {
	if name := localName(proto, reg, pc); name != "?" {
		return name
	}
	return "(temporary)"
}
