// Package stdlib implements the Lua 5.4 standard library for the GoLua VM.
//
// Call [Open] to register all standard library functions in a VM. The
// following modules are always registered: basic functions (print, assert,
// type, etc.), string, math, table, coroutine, load, bit32, utf8, glob, and
// package with require.
//
// Conditional modules require a provider to be set on the VM before calling
// Open:
//   - io: requires [vm.LuaIoProvider] (e.g. [vm.JailedIoProvider])
//   - os: requires [vm.LuaOsProvider] (e.g. [vm.DefaultOsProvider])
//   - debug: requires [vm.LuaDebugProvider] (e.g. [vm.DefaultDebugProvider])
//   - chan: requires [vm.LuaChanProvider] (e.g. [vm.DefaultChanProvider])
//   - time: requires [vm.LuaTimeProvider] (e.g. [vm.DefaultTimeProvider])
//   - exec: requires [vm.LuaProcessProvider] (e.g. [vm.DefaultProcessProvider])
//   - io.popen: requires both of the providers for io and exec
//   - os.execute, os.exit: require [vm.LuaExecProvider] and [vm.LuaExitHandler]
//     besides the provider for os
//   - dofile, loadfile, and require of Lua files: require [vm.LuaCodeProvider]
//     (e.g. [vm.DirCodeProvider])
//   - package.loadlib: requires [vm.LuaLoadLibProvider] (host-defined native module hook)
//
// GoLua extensions beyond Lua 5.4: bit32 (from Lua 5.2), chan (Go channels),
// time (millisecond timing), exec (process control), and glob (Go-style
// pattern matching). The optional HTTP module lives in [stdlib/http].
//
// # Panic convention
//
// All stdlib NativeFuncs run inside [vm.VM.ProtectedCall] boundaries.
// Panics are the Lua error-raising mechanism (caught by recover in
// ProtectedCall), analogous to PUC-Rio Lua's longjmp:
//
//   - panic("bad argument #N ...") = Lua error() for argument validation
//   - panic(&vm.LuaError{Value: v}) = preserves non-string error objects
//   - panic(err.Error()) = re-raises errors from nested ProtectedCalls
//
// These panics are intentional and always caught. They never escape to the
// Go caller. The exception is [vm.LuaExitError], with which
// [vm.DefaultExitHandler] implements os.exit: it passes through every Lua and Go
// call boundary, and the host recovers it.
//
// Lua 5.4 Reference: §6 (standard libraries).
package stdlib

import (
	"github.com/iceisfun/golua/vm"
)

// baseLibrary is the basic functions, which are globals.
var baseLibrary = library{
	{"print", vm.NewNativeFunc(luaPrint)},
	{"assert", vm.NewNativeFunc(luaAssert)},
	{"type", vm.NewNativeFunc(luaType)},
	{"tostring", vm.NewNativeFunc(luaToString)},
	{"tonumber", vm.NewNativeFunc(luaToNumber)},
	{"error", vm.NewNativeFunc(luaError)},
	{"pcall", vm.NewNativeFunc(luaPcall)},
	{"xpcall", vm.NewNativeFunc(luaXpcall)},
	{"pairs", vm.NewNativeFunc(luaPairs)},
	{"ipairs", vm.NewNativeFunc(luaIpairs)},
	{"next", nextFunc},
	{"select", vm.NewNativeFunc(luaSelect)},
	{"rawget", vm.NewNativeFunc(luaRawget)},
	{"rawset", vm.NewNativeFunc(luaRawset)},
	{"rawequal", vm.NewNativeFunc(luaRawequal)},
	{"rawlen", vm.NewNativeFunc(luaRawlen)},
	{"getmetatable", vm.NewNativeFunc(luaGetmetatable)},
	{"setmetatable", vm.NewNativeFunc(luaSetmetatable)},
	{"collectgarbage", vm.NewNativeFunc(luaCollectgarbage)},
	{"warn", vm.NewNativeFunc(luaWarn)},

	// Output inspection helpers for hosts that capture print and warn output.
	{"_lastoutput", vm.NewNativeFunc(luaLastOutput)},
	{"_outputlines", vm.NewNativeFunc(luaOutputLines)},
}

// globalsSizeHint is the size the global table is given up front: the globals
// Open registers with every provider set, and some of the host's and script's.
const globalsSizeHint = 48

// Open registers all standard library functions and modules in the VM.
// Conditional modules (io, os, debug, chan, time, exec) are only registered if
// their corresponding provider has been set on the VM. Open also sets
// _G and _VERSION ("Lua 5.4") as globals.
func Open(v *vm.VM) {
	if g, ok := v.Globals().(*vm.Table); ok {
		g.EnsureHashSize(globalsSizeHint)
	}

	// Basic functions
	for _, f := range baseLibrary {
		v.SetGlobal(f.name, f.value)
	}

	// _G points to the globals table
	v.SetGlobal("_G", vm.NewTable(v.Globals()))

	// _VERSION
	v.SetGlobal("_VERSION", vm.NewString("Lua 5.4"))

	// String library
	openString(v)

	// Math library
	openMath(v)

	// Table library
	openTable(v)

	// Coroutine library
	openCoroutine(v)

	// Load functions (load, loadfile, dofile)
	openLoad(v)

	// IO library (only if IoProvider is set)
	openIo(v)

	// OS library (only if OsProvider is set)
	openOs(v)

	// Debug library (only if DebugProvider is set)
	openDebug(v)

	// Channel library (only if ChanProvider is set)
	openChan(v)

	// Bit32 library (Lua 5.2 compat)
	openBit32(v)

	// UTF-8 library (strict + lax mode)
	openUtf8(v)

	// Glob library (Go-style pattern matching)
	openGlob(v)

	// Time library (only if TimeProvider is set)
	openTime(v)

	// Exec library (only if ProcessProvider is set)
	openExec(v)

	// Package/require (must be last — reads other module globals for package.loaded)
	openPackage(v)
}
