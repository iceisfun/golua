package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iceisfun/golua/compiler"
	"github.com/iceisfun/golua/parser"
	"github.com/iceisfun/golua/stdlib"
	"github.com/iceisfun/golua/vm"
)

func writeTempLua(t *testing.T, dir, name, source string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
		t.Fatalf("write temp lua: %v", err)
	}
	return path
}

func runLuaWithCLIProviders(t *testing.T, testMode bool, scriptDir, source string) ([]vm.Value, error) {
	t.Helper()

	block, err := parser.Parse("test", source)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	proto, err := compiler.Compile("=test", block)
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}

	v := vm.New()
	v.SetOsProvider(vm.NewDefaultOsProvider())
	configureCLIProviders(v, testMode, scriptDir)
	stdlib.Open(v)
	return v.Run(proto)
}

func TestRunCLI_TopLevelNativeErrorIncludesTraceback(t *testing.T) {
	dir := t.TempDir()
	script := writeTempLua(t, dir, "bad_abs.lua", "math.abs()\n")

	var stderr bytes.Buffer
	exitCode := runCLI([]string{"lua", script}, &stderr)
	if exitCode != 1 {
		t.Fatalf("exit code = %d, want 1", exitCode)
	}

	msg := stderr.String()
	if !strings.Contains(msg, "lua: ") {
		t.Fatalf("expected program prefix, got: %s", msg)
	}
	if !strings.Contains(msg, "[C]: in function 'math.abs'") {
		t.Fatalf("expected native traceback frame, got: %s", msg)
	}
	if !strings.Contains(msg, "in main chunk") {
		t.Fatalf("expected main chunk frame, got: %s", msg)
	}
}

func TestRunCLI_HookErrorIncludesHookTraceback(t *testing.T) {
	dir := t.TempDir()
	source := "debug.sethook(function() error(debug.traceback('hookboom', 0)) end, 'c')\npcall(function() end)\n"
	script := writeTempLua(t, dir, "hook_err.lua", source)

	var stderr bytes.Buffer
	exitCode := runCLI([]string{"lua", script}, &stderr)
	if exitCode != 1 {
		t.Fatalf("exit code = %d, want 1", exitCode)
	}

	msg := stderr.String()
	if !strings.Contains(msg, "in hook '?'") {
		t.Fatalf("expected hook frame, got: %s", msg)
	}
	if !strings.Contains(msg, "[C]: in function 'error'") {
		t.Fatalf("expected outer traceback for hook error, got: %s", msg)
	}
}

// TestRunCLI_TostringErrorShowsCombinedTraceback verifies that when
// error(obj) is called with a table whose __tostring itself errors,
// the output includes both the inner __tostring traceback AND the
// outer error() site, matching C Lua's combined traceback.
func TestRunCLI_TostringErrorShowsCombinedTraceback(t *testing.T) {
	dir := t.TempDir()
	source := `local mt = {
  __tostring = function()
    error("inner")
  end
}
error(setmetatable({}, mt))
`
	script := writeTempLua(t, dir, "tostring_err.lua", source)

	var stderr bytes.Buffer
	exitCode := runCLI([]string{"lua", script}, &stderr)
	if exitCode != 1 {
		t.Fatalf("exit code = %d, want 1", exitCode)
	}

	msg := stderr.String()
	// Inner error message should be present
	if !strings.Contains(msg, "inner") {
		t.Fatalf("expected 'inner' error message, got: %s", msg)
	}
	// Inner __tostring frame
	if !strings.Contains(msg, "in function <") {
		t.Fatalf("expected inner __tostring frame, got: %s", msg)
	}
	// Outer error() call site from main chunk
	if !strings.Contains(msg, "in main chunk") {
		t.Fatalf("expected outer 'in main chunk' frame, got: %s", msg)
	}
}

// TestRunCLI_TransformedErrorTostringPreservesInnerTraceback verifies that a
// transformed error object returned from xpcall still carries the inner
// __tostring failure traceback when later stringified at the CLI top level.
func TestRunCLI_TransformedErrorTostringPreservesInnerTraceback(t *testing.T) {
	dir := t.TempDir()
	source := `local ok, err = xpcall(function()
  error(setmetatable({}, {
    __tostring = function()
      error("inner")
    end,
  }))
end, function(e)
  return e
end)
print(ok)
print(tostring(err))
`
	script := writeTempLua(t, dir, "transformed_tostring_err.lua", source)

	var stderr bytes.Buffer
	exitCode := runCLI([]string{"lua", script}, &stderr)
	if exitCode != 1 {
		t.Fatalf("exit code = %d, want 1", exitCode)
	}

	msg := stderr.String()
	if !strings.Contains(msg, "inner") {
		t.Fatalf("expected inner error message, got: %s", msg)
	}
	if !strings.Contains(msg, "[C]: in function 'error'") {
		t.Fatalf("expected inner error frame, got: %s", msg)
	}
	if !strings.Contains(msg, "in function <") {
		t.Fatalf("expected inner __tostring frame, got: %s", msg)
	}
	if !strings.Contains(msg, "[C]: in function 'tostring'") {
		t.Fatalf("expected outer tostring frame, got: %s", msg)
	}
}

func TestConfigureCLIProviders_TestModeUsesJailedIO(t *testing.T) {
	dir := t.TempDir()
	results, err := runLuaWithCLIProviders(t, true, dir, `
		local f, openErr = io.open("probe.txt", "w")
		return f == nil, type(openErr) == "string"
	`)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if len(results) != 2 || !results[0].AsBool() || !results[1].AsBool() {
		t.Fatalf("unexpected results: %#v", results)
	}
}

func TestConfigureCLIProviders_DefaultModeAllowsWrite(t *testing.T) {
	dir := t.TempDir()
	results, err := runLuaWithCLIProviders(t, false, dir, `
		local f, openErr = io.open("probe.txt", "w")
		if not f then
			return false, openErr
		end
		f:write("ok")
		f:close()
		return true, io.open("probe.txt", "r") ~= nil
	`)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if len(results) != 2 || !results[0].AsBool() || !results[1].AsBool() {
		t.Fatalf("unexpected results: %#v", results)
	}
	if _, err := os.Stat(filepath.Join(dir, "probe.txt")); err != nil {
		t.Fatalf("expected written file: %v", err)
	}
}

func TestConfigureCLIProviders_DefaultModeEnablesPopen(t *testing.T) {
	dir := t.TempDir()
	// io.popen should be available (and functional) in default CLI mode, matching
	// reference standalone Lua which exposes both os.execute and io.popen.
	results, err := runLuaWithCLIProviders(t, false, dir, `
		if type(io.popen) ~= "function" then
			return false, "io.popen not a function: " .. type(io.popen)
		end
		local f, openErr = io.popen("echo hello")
		if not f then
			return false, "popen failed: " .. tostring(openErr)
		end
		local out = f:read("a")
		f:close()
		return out == "hello\n", out
	`)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if len(results) < 1 || !results[0].AsBool() {
		t.Fatalf("io.popen did not work as expected: %#v", results)
	}
}

func TestConfigureCLIProviders_TestModeNoPopen(t *testing.T) {
	dir := t.TempDir()
	// Jailed/test mode must NOT expose io.popen (no process provider set).
	results, err := runLuaWithCLIProviders(t, true, dir, `
		return io.popen == nil
	`)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if len(results) != 1 || !results[0].AsBool() {
		t.Fatalf("expected io.popen to be nil in test mode: %#v", results)
	}
}

func TestRunCLI_DoubleDashStopsOptionParsing(t *testing.T) {
	dir := t.TempDir()
	script := writeTempLua(t, dir, "-e", `print("ok")`)

	var stderr bytes.Buffer
	exitCode := runCLI([]string{"lua", "--", script}, &stderr)
	if exitCode != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", exitCode, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr, got: %q", stderr.String())
	}
}

// TestRunCLI_ExitInErrorTostring checks that os.exit called while an uncaught
// error object is being formatted ends the run with its status, silently, as in
// lua.c, whichever part of the command line raised the error.
func TestRunCLI_ExitInErrorTostring(t *testing.T) {
	t.Setenv("LUA_INIT_5_4", "")
	const raise = `error(setmetatable({}, {__tostring = function() os.exit(7) end}))`
	const nested = `error(setmetatable({}, {__tostring = function() ` + raise + ` end}))`
	dir := t.TempDir()
	check := func(t *testing.T, args ...string) {
		t.Helper()
		var stderr bytes.Buffer
		if code := runCLI(append([]string{"lua"}, args...), &stderr); code != 7 || stderr.Len() != 0 {
			t.Errorf("exit status %d, stderr %q; want 7 and no output", code, stderr.String())
		}
	}
	t.Run("script", func(t *testing.T) { check(t, writeTempLua(t, dir, "exit.lua", raise)) })
	t.Run("error in __tostring", func(t *testing.T) { check(t, writeTempLua(t, dir, "nested.lua", nested)) })
	t.Run("-e", func(t *testing.T) { check(t, "-e", raise) })
	t.Run("LUA_INIT", func(t *testing.T) {
		t.Setenv("LUA_INIT_5_4", raise)
		check(t, "-e", "local x = 1")
	})
}
