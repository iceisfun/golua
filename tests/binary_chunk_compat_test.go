package tests

import (
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iceisfun/golua/compiler"
	"github.com/iceisfun/golua/stdlib"
	"github.com/iceisfun/golua/vm"
)

// The tests here cover the exchange of binary chunks with PUC-Rio Lua 5.4 in
// both directions, and the loading of chunks written by GoLua v1.1.1, which
// used an instruction encoding of its own under the same header.

const chunkDir = "testdata/chunks"

// chunkCases runs a script that ends with the statement body, which sees the
// functions of cases.lua as names[i] and funcs[i], and returns its results.
func chunkCases(t *testing.T, body string) []vm.Value {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(chunkDir, "cases.lua"))
	if err != nil {
		t.Fatal(err)
	}
	proto, err := compileLua("cases.lua", "local cases = (function() "+string(src)+` end)()
		local names, funcs = {}, {}
		for i = 1, #cases, 2 do
			names[#names + 1], funcs[#funcs + 1] = cases[i], cases[i + 1]
		end
		`+body)
	if err != nil {
		t.Fatal(err)
	}
	v := vm.New()
	stdlib.Open(v)
	results, err := v.Run(proto)
	if err != nil {
		t.Fatal(err)
	}
	return results
}

// wantChunkResults returns what each case returns when compiled from source.
func wantChunkResults(t *testing.T) map[string]string {
	t.Helper()
	results := chunkCases(t, `
		local r = {}
		for i, f in ipairs(funcs) do r[#r + 1] = names[i]; r[#r + 1] = f() end
		return table.unpack(r)`)
	want := map[string]string{}
	for i := 0; i < len(results); i += 2 {
		want[results[i].AsString()] = results[i+1].AsString()
	}
	return want
}

// callChunk loads a chunk and calls it.
func callChunk(t *testing.T, chunk []byte) (string, error) {
	t.Helper()
	v := vm.New()
	stdlib.Open(v)
	v.SetGlobal("chunk", vm.NewString(string(chunk)))
	proto, err := compileLua("load", `return assert(load(chunk, "=chunk", "b"))()`)
	if err != nil {
		t.Fatal(err)
	}
	results, err := v.Run(proto)
	if err != nil {
		return "", err
	}
	return results[0].AsString(), nil
}

// redump loads a chunk and dumps it again.
func redump(t *testing.T, chunk []byte, strip bool) []byte {
	t.Helper()
	v := vm.New()
	stdlib.Open(v)
	v.SetGlobal("chunk", vm.NewString(string(chunk)))
	proto, err := compileLua("redump", fmt.Sprintf(`return string.dump(assert(load(chunk, "=chunk", "b")), %t)`, strip))
	if err != nil {
		t.Fatal(err)
	}
	results, err := v.Run(proto)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(results[0].AsString())
}

type storedChunk struct {
	name, kind string
	data       []byte
}

func storedChunks(t *testing.T, file string) []storedChunk {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(chunkDir, file))
	if err != nil {
		t.Fatal(err)
	}
	var chunks []storedChunk
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		f := strings.Fields(line)
		chunk, err := hex.DecodeString(f[2])
		if err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, storedChunk{f[0], f[1], chunk})
	}
	return chunks
}

// TestLoadStoredChunks loads chunks that other implementations wrote, and also
// what string.dump makes of them.
func TestLoadStoredChunks(t *testing.T) {
	want := wantChunkResults(t)
	for _, file := range []string{"golua-v1.1.1.txt", "lua5.4.8.txt"} {
		for _, c := range storedChunks(t, file) {
			t.Run(file+"/"+c.name+"/"+c.kind, func(t *testing.T) {
				check := func(what string, chunk []byte) {
					t.Helper()
					got, err := callChunk(t, chunk)
					if err != nil {
						t.Fatalf("%s: %v", what, err)
					}
					if got != want[c.name] {
						t.Errorf("%s:\n got %s\nwant %s", what, got, want[c.name])
					}
				}
				check("loaded", c.data)
				again := redump(t, c.data, c.kind == "stripped")
				check("dumped again", again)
				// A method name whose constant does not fit SELF takes a
				// different instruction here.
				if file == "lua5.4.8.txt" && c.name != "manyconstants" && string(again) != string(c.data) {
					t.Error("a chunk from Lua 5.4.8 changed when dumped again")
				}
			})
		}
	}
}

// referenceLua returns the path of a PUC-Rio Lua 5.4 interpreter.
func referenceLua(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"lua5.4.8", "lua5.4"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	t.Skip("no reference Lua 5.4 interpreter")
	return ""
}

// callInReference has the reference implementation load a chunk and call it.
func callInReference(t *testing.T, lua string, chunk []byte) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "chunk")
	if err := os.WriteFile(file, chunk, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(lua, "-e", fmt.Sprintf(`io.write(assert(loadfile(%q, "b"))())`, file)).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

// TestDumpRunsInReference has the reference implementation run what string.dump
// writes, for functions compiled here and for ones from GoLua v1.1.1.
func TestDumpRunsInReference(t *testing.T) {
	lua := referenceLua(t)
	want := wantChunkResults(t)
	dumps := chunkCases(t, `
		local r = {}
		for i, f in ipairs(funcs) do
			r[#r + 1] = names[i]; r[#r + 1] = string.dump(f); r[#r + 1] = string.dump(f, true)
		end
		return table.unpack(r)`)
	for i := 0; i < len(dumps); i += 3 {
		name := dumps[i].AsString()
		for j, kind := range []string{"full", "stripped"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				chunk := []byte(dumps[i+1+j].AsString())
				if got := callInReference(t, lua, chunk); got != want[name] {
					t.Errorf("\n got %s\nwant %s", got, want[name])
				}
			})
		}
	}
	for _, c := range storedChunks(t, "golua-v1.1.1.txt") {
		t.Run("v1.1.1/"+c.name+"/"+c.kind, func(t *testing.T) {
			chunk := redump(t, c.data, c.kind == "stripped")
			if got := callInReference(t, lua, chunk); got != want[c.name] {
				t.Errorf("\n got %s\nwant %s", got, want[c.name])
			}
		})
	}
}

// TestUndumpRejectsMixedEncodings: GoLua v1.1.1 could load a chunk from the
// reference implementation, run it wrongly, and dump it with some instructions
// in one encoding and some in the other. Such a chunk must not run.
func TestUndumpRejectsMixedEncodings(t *testing.T) {
	inst := func(insts ...compiler.Instruction) []byte {
		code := make([]byte, 0, 4*len(insts))
		for _, i := range insts {
			code = append(code, byte(i), byte(i>>8), byte(i>>16), byte(i>>24))
		}
		return code
	}
	chunk := func(insts ...compiler.Instruction) []byte {
		b := []byte("\x1bLua\x54\x00\x19\x93\r\n\x1a\n\x04\x08\x08" +
			"\x78\x56\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x28\x77\x40\x00")
		b = append(b, 0x80, 0x80, 0x80, 0, 0, 10) // source, lines, params, vararg, stack
		b = append(b, 0x80|byte(len(insts)))
		b = append(b, inst(insts...)...)
		return append(b, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80)
	}
	const refExtraArg = compiler.OpCode(82)
	add := compiler.ABC(compiler.OP_ADD, 0, 0, 1, 0)
	ref := []compiler.Instruction{
		compiler.ABC(compiler.OP_NEWTABLE, 0, 0, 0, 0), compiler.Ax(refExtraArg, 0),
		add, compiler.ABC(compiler.OP_MMBIN, 0, 1, 6, 0),
	}
	old := []compiler.Instruction{
		compiler.ABC(compiler.OP_NEWTABLE, 0, 0, 0, 0),
		add, compiler.ABC(compiler.OP_MMBIN, 0, 1, 0, 0),
	}
	ret := compiler.ABC(compiler.OP_RETURN0, 0, 1, 0, 0)

	for name, tt := range map[string]struct {
		code []compiler.Instruction
		err  string
	}{
		"reference": {append(ref[:4:4], ret), ""},
		"v1.1.1":    {append(old[:3:3], ret), ""},
		"mixed":     {append(append(ref[:2:2], old[1:]...), ret), "mixed instruction encodings"},
		"mixed too": {append(append(old[:1:1], ref[2:]...), ret), "mixed instruction encodings"},
		"no such metamethod": {[]compiler.Instruction{
			add, compiler.ABC(compiler.OP_MMBIN, 0, 1, 1, 0), ret}, "malformed code"},
		"no metamethod":         {[]compiler.Instruction{add, ret}, "malformed code"},
		"loop without a start":  {[]compiler.Instruction{compiler.ABx(compiler.OP_FORLOOP, 0, 0), ret}, "malformed code"},
		"no such instruction":   {[]compiler.Instruction{compiler.ABC(100, 0, 0, 0, 0), ret}, "malformed code"},
		"jump out of the code":  {[]compiler.Instruction{compiler.SJ(compiler.OP_JMP, 5, 0), ret}, "malformed code"},
		"stray extra argument":  {[]compiler.Instruction{compiler.Ax(refExtraArg, 0), ret}, "malformed code"},
		"truncated constructor": {[]compiler.Instruction{compiler.ABC(compiler.OP_NEWTABLE, 0, 0, 0, 1)}, "malformed code"},
	} {
		_, _, err := compiler.Undump(chunk(tt.code...), "test")
		switch {
		case tt.err == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)):
			t.Errorf("%s: got error %v, want %q", name, err, tt.err)
		}
	}
}

// TestImmediateShiftFromReference runs the shift instructions with an immediate
// operand, which only the reference compiler emits.
func TestImmediateShiftFromReference(t *testing.T) {
	lua := referenceLua(t)
	src := `
		local function try(f, ...) return tostring(select(2, pcall(f, ...))) end
		local t = setmetatable({}, {__shl = function(a, b) return type(a) .. "<<" .. type(b) end,
			__shr = function(a, b) return type(a) .. ">>" .. type(b) end})
		local r = {}
		for _, x in ipairs{0, 1, -1, 63, 64, -64, 5.0, 1.5, "3", math.mininteger, t, print} do
			r[#r + 1] = try(function(x) return x << 3 end, x)
			r[#r + 1] = try(function(x) return x >> 3 end, x)
			r[#r + 1] = try(function(x) return x << -3 end, x)
			r[#r + 1] = try(function(x) return x << 127 end, x)
			r[#r + 1] = try(function(x) return 9 << x end, x)
			r[#r + 1] = try(function(x) return -9 << x end, x)
			r[#r + 1] = try(function(x) x = x << 1 return x end, x)
			r[#r + 1] = try(function(x) return ({x = x}).x << 1 end, x)
		end
		return table.concat(r, " ")`
	out, err := exec.Command(lua, "-e", fmt.Sprintf(`
		local f = assert(load(%q, "=c"))
		io.write(f(), "\n", string.dump(f))`, src)).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want, chunk, _ := strings.Cut(string(out), "\n")
	got, err := callChunk(t, []byte(chunk))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
}
