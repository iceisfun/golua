package golua_test

import (
	"testing"

	"github.com/iceisfun/golua/compiler"
	"github.com/iceisfun/golua/parser"
)

// Lua 5.4 does not reserve "global", so it is valid wherever a name is.
func TestGlobalIsAnOrdinaryName(t *testing.T) {
	tests := []struct{ name, source, want string }{
		{"assignment", `global = 5 print(global, _G.global)`, "5\t5"},
		{"multiple assignment", `local a; global, a = 1, 2 a, global = global, a print(global, a)`, "2\t1"},
		{"local", `local global = 1; global = global + 1 print(global)`, "2"},
		{"local attrib", `local global <const> = 7 print(global)`, "7"},
		{"local function", `local function global(n) return n end print(global(3))`, "3"},
		{"function statement", `function global() return 4 end print(global())`, "4"},
		{"method and field function", `t = {} function t.global() return 1 end function t:global2() return 2 end
			function t:global() return self == t end print(t:global(), t:global2())`, "true\t2"},
		{"field", `local t = {global = 1, 2} t.global = t.global + t["global"] print(t.global)`, "2"},
		{"parameter", `print((function(global, ...) return global, ... end)(1, 2))`, "1\t2"},
		{"for loops", `for global = 1, 2 do print(global) end for global, v in ipairs{9} do print(global, v) end`, "1\n2\n1\t9"},
		{"goto and label", `goto global; print("skipped") ::global:: print("ok")`, "ok"},
		{"call forms", `global = function(x) return function() print(type(x)) end end
			global(1)() global"s"() global{}() global[[s]]()`, "number\nstring\ntable\nstring"},
		{"statement starting with a suffix", `global = {m = {}} global.m.x = 1 global["y"] = 2
			function global:f() print(self.m.x, self.y) end global:f()`, "1\t2"},
		{"end of an expression", `global = 1 local x = global local y = -global repeat until global print(x, y, global)`, "1\t-1\t1"},
		{"operators", `local global = 3 print(global * 2, global < 4, not global, #{global}, 1 + global)`, "6\ttrue\tfalse\t1\t4"},
		{"upvalue", `local global = 1 local function f() global = global + 1 return global end f() print(f())`, "3"},
		{"name on the next line", "global\n= 6\nprint(global)", "6"},
		{"load", `print(load("return global", "=x", "t", {global = 8})())`, "8"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runLuaCapture(t, tt.source); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// The global declarations are an extension. Each form is a syntax error in
// Lua 5.4, so keeping them takes nothing away from valid scripts.
func TestGlobalDeclarationsStillAccepted(t *testing.T) {
	tests := []struct{ name, source, want string }{
		{"value", `global x = 1 print(x, _G.x)`, "1\t1"},
		{"no value", `x = 3 global x print(x)`, "3"},
		{"list", `global x, y = 1, 2 print(x, y)`, "1\t2"},
		{"attrib after name", `global x <const> = 1 print(x)`, "1"},
		{"attrib before name", `global <const> x, y = 1, 2 print(x, y)`, "1\t2"},
		{"star", `global * global <const> * print("ok")`, "ok"},
		{"function", `global function f(n) return n + 1 end print(f(1))`, "2"},
		{"after an expression", `local a = 1 global x = a print(x)`, "1"},
		{"split over lines", "global\nx = 1 print(x)", "1"},
		{"declaring the name global", `global global = 5 print(global)`, "5"},
		{"function named global", `global function global() return 1 end print(global())`, "1"},
		{"mixed with the name", `global = 1 global x = global print(x)`, "1"},
		{"local _ENV", `local print, _ENV = print, {} global x = 1 global function f() end print(_ENV.x, _ENV.f == f)`, "1\ttrue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runLuaCapture(t, tt.source); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGlobalNameSyntaxErrors(t *testing.T) {
	tests := []struct{ source, want string }{
		{`global`, "test:1: syntax error near <eof>"},
		{`global 5`, "test:1: syntax error near '5'"},
		{"global\n\"abc", `test:2: unfinished string near <eof>`},
		// The error reported is the first one, not one from a later token.
		{"global $ \"abc", "test:1: syntax error near '$'"},
		{"global 0x \"abc", "test:1: malformed number near '0x'"},
		{`x = global = 1`, "test:1: unexpected symbol near '='"},
	}
	for _, tt := range tests {
		block, err := parser.Parse("test", tt.source)
		if err == nil {
			_, err = compiler.Compile("test", block)
		}
		if err == nil || err.Error() != tt.want {
			t.Errorf("%q: got %v, want %s", tt.source, err, tt.want)
		}
	}
}
