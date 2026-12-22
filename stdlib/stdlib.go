// Package stdlib implements the Lua 5.5 standard library for the GoLua VM.
//
// Call [Open] to register all standard library functions in a VM. The
// following are always registered: basic functions (print, assert, type, load,
// etc.), string, math, table, coroutine, utf8, package (with require), bit32,
// and glob.
//
// Conditional modules require a provider to be set on the VM before calling
// Open:
//   - io: requires [vm.LuaIoProvider] (e.g. [vm.JailedIoProvider])
//   - os: requires [vm.LuaOsProvider] (e.g. [vm.DefaultOsProvider])
//   - debug: requires [vm.LuaDebugProvider] (e.g. [vm.DefaultDebugProvider])
//   - chan: requires [vm.LuaChanProvider] (e.g. [vm.DefaultChanProvider])
//   - time: requires [vm.LuaTimeProvider] (e.g. [vm.DefaultTimeProvider])
//   - exec: requires [vm.LuaProcessProvider] (e.g. [vm.DefaultProcessProvider])
//   - package.loadlib: always present, but fails with "absent" without a
//     [vm.LuaLoadLibProvider] (host-defined native module hook)
//
// GoLua extensions beyond Lua 5.5: bit32 (from Lua 5.2), chan (Go channels),
// time (millisecond timing), exec (process control), and glob (Go-style
// pattern matching). The optional HTTP module lives in [stdlib/http].
//
// # Panic convention
//
// All stdlib NativeFuncs run inside [vm.VM.Run] or [vm.VM.ProtectedCall].
// Panics are the Lua error-raising mechanism (caught by recover in
// those methods), analogous to PUC-Rio Lua's longjmp:
//
//   - panic("bad argument #N ...") = Lua error() for argument validation
//   - panic(&vm.LuaError{Value: v}) = preserves non-string error objects
//   - panic(err.Error()) = re-raises errors from nested ProtectedCalls
//
// These panics are intentional. Run and ProtectedCall return them to the Go
// caller as errors.
//
// Lua 5.5 Reference: §6 (standard libraries).
package stdlib

import (
	"github.com/iceisfun/golua/v2/vm"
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
// _G and _VERSION ("Lua 5.5") as globals.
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
	v.SetGlobal("_VERSION", vm.NewString("Lua 5.5"))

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
