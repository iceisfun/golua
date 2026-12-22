package compiler_test

// Running GoLua's string.dump output in reference Lua, and that of released
// versions of GoLua here.
//
// Reference Lua has no bytecode verifier, so code it cannot run may crash it or
// send it into a loop: it runs in a process of its own, under limits.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iceisfun/golua/v2/compiler"
	"github.com/iceisfun/golua/v2/vm"
)

const refLuaBin = "lua5.5.0"

// runChunkInReference runs a binary chunk in reference Lua and returns what it
// printed. The collector never rests meanwhile, so that a value held in a
// register the reference VM does not know about is soon lost.
func runChunkInReference(t *testing.T, chunk []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "chunk.luac")
	if err := os.WriteFile(path, chunk, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `ulimit -v 4000000; exec "$@"`, "sh", refLuaBin, "-e",
		`collectgarbage("incremental") collectgarbage("param", "pause", 0) `+
			`collectgarbage("param", "stepmul", 100000) collectgarbage("param", "stepsize", 1)`,
		path)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Errorf("%s: %v\n%s", refLuaBin, err, stderr.String())
	}
	return strings.TrimSuffix(stdout.String(), "\n")
}

// listTo returns "1, 2, ..., n".
func listTo(n int) string { return strings.TrimSuffix(strings.Repeat("7, ", n), ", ") }

var referenceExecCorpus = []struct{ name, src, want string }{
	{"empty table", `
local a, b = {}, 1
local t = {{}, {{}}}
a.x = b
print(a.x, b, #t, #t[2], type(t[2][1]))`,
		"1\t1\t2\t1\ttable"},
	{"table in branches", `
for i = 1, 3 do
  local t = i == 2 and {} or {i}
  if #t == 0 then t = {i, i} else t = {} end
  print(#t)
end`, "0\n2\n0"},
	{"table sizes", `
local a, b = {` + listTo(1023) + `}, {` + listTo(1024) + `}
local c, d = {` + listTo(1025) + `}, {` + listTo(2048) + `, x = 1}
local e = {` + listTo(3000) + `, ...}
print(#a, #b, #c, #d, d.x, #e)`, "1023\t1024\t1025\t2048\t1\t3000"},
	{"vararg returns", `
local function id(...) return ... end
local function f(a, b, ...) if a then return ... elseif b then return end return id(...) end
local function g(...) local x, y = ... return y end
local function h(...) return select('#', ...), (...) end
local function none(...) end
print(f(1, 2, 3, 4)) print(f(nil, 1, 2)) print(f(nil, nil, 5, 6))
print(g(1, 2, 3), h(nil, 3)) print(none(1, 2, 3))
local function r(n, ...) if n > 0 then return r(n - 1, n, ...) end return ... end
print(r(5)) print((r(5)))`,
		"3\t4\n\n5\t6\n2\t2\tnil\n\n1\t2\t3\t4\t5\n1"},
	{"vararg table", `
local function f(a, ...t) t[1], t[2] = t[2], t[1] return a, t.n, #t, ... end
print(f(1, 2, 3))
local function g(...t) t.n = 1 local x, y = ... return {...}, x, y end
local t, x, y = g(8, 9) print(#t, x, y)
local function h(...t) return function() return t[2] end end
print(h(5, 6)())
print(pcall(function(...t) t.n = 'x' return ... end))`,
		"1\t2\t2\t3\t2\n1\t8\tnil\n6\nfalse\tcase:8: vararg table has no proper 'n'"},
	{"captured locals", `
local fs = {}
local function make(n) local c = n return function(d) c = c + d return c end end
for i = 1, 3 do fs[i] = make(i) end
local function rec(n) local v = n local get = function() return v end if n == 0 then return get end return rec(n - 1) end
local get = rec(50)
print(fs[1](10), fs[2](10), fs[3](10), fs[1](1), get())
local function nothing() local v = 1 fs[4] = function() v = v + 1 return v end end
nothing() make(1) print(fs[4](), fs[4]())`,
		"11\t12\t13\t12\t0\n2\t3"},
	{"to-be-closed", `
local function c(n) return setmetatable({}, {__close = function() io.write(n, ' ') end}) end
local function f(x, ...) local a <close> = c('a') local b <close> = c('b') if x then return ... end end
print(f(true, 1, 2)) print(f(false))
for i in next, {1}, nil, c('loop') do local d <close> = c('d') end
print(pcall(function() local e <close> = c('e') error('x', 0) end))`,
		"b a 1\t2\nb a \nd loop e false\tx"},
	{"code ending in a branch", `
local function f(x) if x then return 1 end end
local function g(x) if x then return f(x) end end
local function h(x) while true do if x then return x end break end end
print(f(1), g(1), h(1)) print(f(), g(), h())`,
		"1\t1\t1\nnil\tnil"},
	{"long names", `
local t = {a_field_name_longer_than_the_forty_characters_of_a_short_string = 1}
t.a_field_name_longer_than_the_forty_characters_of_a_short_string =
  t.a_field_name_longer_than_the_forty_characters_of_a_short_string + 1
function t:a_field_name_longer_than_the_forty_characters_of_a_short_method(x) return self, x end
a_field_name_longer_than_the_forty_characters_of_a_global_variable = t
local n = 0 for _ in pairs(t) do n = n + 1 end
print(n, t["a_field_name_longer_than_the_forty_characters_of_a_short_" .. "string"],
  select(2, t:a_field_name_longer_than_the_forty_characters_of_a_short_method(3)),
  _ENV["a_field_name_longer_than_the_forty_characters_of_a_" .. "global_variable"] == t)`,
		"2\t2\t3\ttrue"},
	// The function must not be created right in f's register: the loop's own
	// registers lie above it.
	{"function assigned to an outer local", `
local f, g
for i, a, b in ipairs({` + listTo(200) + `}) do
  f = function(...) return i, ... end
  g, f = f, function() return {i, i} end
  if i % 50 == 0 then io.write(g(1), ' ', #f(), ' ') end
end
print()`, "50 2 100 2 150 2 200 2 "},
	{"yields", `
local yield = coroutine.yield
local function f(...) return yield(...) end
local function g(...) local n = select('#', ...) local h = function() return n end return yield(h()) end
local o = {m = yield}
local function m(x) return o:m(x) end
for _, fn in ipairs{f, g, m} do
  local co = coroutine.wrap(function(...) return 'done', fn(...) end)
  co(1, 2) print(co(3, 4, 5))
end
local M M = setmetatable({}, {__add = function(a, b) return yield('add') end,
  __concat = function(a, b) return yield('concat') end, __lt = function() return yield('lt') end,
  __index = function(t, k) return yield(k) end, __eq = function() return yield('eq') end,
  __newindex = function(t, k) yield(k) end, __call = yield, __len = function() return yield('len') end,
  __close = function() yield('close') end})
local co = coroutine.wrap(function(...)
  local r = {M + 1, 2 + M, 'a' .. M .. 'b', M < 1, 1 > M, M.key, M == setmetatable({}, getmetatable(M)), #M}
  M.new = 1
  do local c <close> = M end
  for i in M do r[#r + 1] = i break end
  local function t(...) local c <close> = M return ... end
  r[#r + 1] = select('#', t(1, 2, ...))
  return table.concat(r, ' ', 1, 3), r[4], r[5], table.concat(r, ' ', 6, 6), r[7], table.concat(r, ' ', 8)
end)
local v, n = {co(9, 9)}, 0
while #v < 6 do n = n + 1 io.write(rawequal(v[1], M) and 'call' or v[1], ' ') v = {co(n)} end
print() print(table.unpack(v))`,
		"done\t3\t4\t5\ndone\t3\t4\t5\ndone\t3\t4\t5\n" +
			"add add concat lt lt key eq len new close call close \n1 2 a3\ttrue\ttrue\t6\ttrue\t8 11 4"},
	{"collections in a loop", `
local x = setmetatable({{}}, {__mode = 'v'})
local n = 0
while x[1] do local a = n .. n .. n n = n + 1 if n > 1e6 then error('not collected') end end
print(x[1])`, "nil"},
	{"operators and loops", `
local M = setmetatable({}, {__add = function(a, b) return type(a) .. type(b) end,
  __sub = function(a, b) return b end, __shl = function() return 'shl' end, __lt = function() return true end})
print(M + 1, 1 + M, M - 5, M << 2, M < 1, 3 > M, 7 // 2, 7 % -3, 2^3, 6 & 3, 6 | 1, 6 ~ 3, 1 << 4, -8 >> 60, ~0)
local s = 0
for i = 1, 3 do s = s + i end for i = 3, 1, -1 do s = s * i end for x = 1.0, 2, 0.5 do s = s - x end
while s > 20 do s = s - 5 end repeat s = s + 1 until s > 25
for k, v in pairs({4}) do s = s + k + v end
do goto done s = 0 ::done:: end
global gv = 5
global function gf() return gv end
global print
print(s, gf(), s == 31.5 and 'y' or 'n', not s)`,
		"tablenumber\tnumbertable\t5\tshl\ttrue\ttrue\t3\t-2\t8.0\t2\t7\t5\t16\t15\t-1\n30.5\t5\tn\tfalse"},
}

func TestReferenceRunsGoLuaDumps(t *testing.T) {
	if _, err := exec.LookPath(refLuaBin); err != nil {
		t.Skipf("%s not available: %v", refLuaBin, err)
	}
	for _, tc := range referenceExecCorpus {
		t.Run(tc.name, func(t *testing.T) {
			for _, strip := range []bool{false, true} {
				want := tc.want
				if strip {
					want = strings.ReplaceAll(want, "case:8:", "?:?:")
				}
				chunk := goluaDump(t, "=case", tc.src, strip)
				if got := runChunkInReference(t, chunk); got != want {
					t.Errorf("strip=%v: %s printed\n%s\nwant\n%s", strip, refLuaBin, got, want)
				}
			}
		})
	}
}

// Dumps made by a released version must keep running, whatever form the code
// generator gives its code since.
func TestReleasedDumpsStillRun(t *testing.T) {
	const want = "0 3 1 2 4|1100 1 1023 1024 1025 1100|1 4 8|1 nil 0|2 3|nil|1 2 3 3|2 x|1 y|closed|4 5|7|49 55"
	src, err := os.ReadFile("testdata/dump_v2.0.6.lua")
	if err != nil {
		t.Fatal(err)
	}
	const load = "local data = ...\nreturn assert(load(data))()\n"
	if got := luaString(t, load, vm.NewString(string(src))); got != want {
		t.Errorf("source: got %q, want %q", got, want)
	}
	for _, name := range []string{"dump_v2.0.6.luac", "dump_v2.0.6_stripped.luac"} {
		chunk, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if got := luaString(t, load, vm.NewString(string(chunk))); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
		// Loading and dumping it again changes nothing.
		again := reDump(t, chunk, strings.Contains(name, "stripped"))
		if !bytes.Equal(again, chunk) {
			t.Errorf("%s: %s", name, firstDiff(again, chunk))
		}
	}
}

// GoLua v2.0.6 accepted a loop body one instruction too long for the back jump
// a dump can hold, and dumped it with the jump cut short.
func TestLoopJumpTooLongForDumpIsRejected(t *testing.T) {
	for _, ops := range [][2]compiler.OpCode{
		{compiler.OP_FORPREP, compiler.OP_FORLOOP}, {compiler.OP_TFORPREP, compiler.OP_TFORLOOP},
	} {
		for _, tc := range []struct {
			body int // instructions between the two
			ok   bool
		}{{compiler.MaxArgBx - 1, true}, {compiler.MaxArgBx, false}} {
			code := make([]compiler.Instruction, tc.body+2)
			code[0] = compiler.ABx(ops[0], 0, tc.body)
			code[tc.body+1] = compiler.ABx(ops[1], 0, tc.body)
			back := compiler.CodeToRef(code)
			if err := compiler.CodeFromRef(back); (err == nil) != tc.ok {
				t.Errorf("%s over %d instructions: error %v", compiler.OpName(ops[1]), tc.body, err)
			} else if tc.ok && back[tc.body+1] != code[tc.body+1] {
				t.Errorf("%s over %d instructions: jump %d, want %d", compiler.OpName(ops[1]), tc.body,
					back[tc.body+1].Bx(), tc.body)
			}
		}
	}
}
