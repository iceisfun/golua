package bench

import (
	"context"
	"testing"
	"time"

	"github.com/iceisfun/golua/v2/compiler"
	"github.com/iceisfun/golua/v2/parser"
	"github.com/iceisfun/golua/v2/stdlib"
	"github.com/iceisfun/golua/v2/vm"
)

// The benchmarks in this file measure what a Go service embedding golua pays
// per VM and per request, around the Lua code itself.

// embedScript is a small request handler of the kind a service embeds.
const embedScript = `
local M = {}
local allowed = { GET = true, HEAD = true, POST = true }

function M.add(a, b) return a + b end

function M.authorize(req)
  if not allowed[req.method] then return false, "method" end
  local user = req.user
  if not user or not user.name then return false, "anonymous" end
  if user.role == "admin" then return true end
  for i, prefix in ipairs(req.scopes) do
    if req.path:sub(1, #prefix) == prefix then return true, prefix end
  end
  return false, "scope"
end

function M.build(id)
  return { id = id, status = 200, body = "item:" .. id,
           headers = { type = "text/plain", cache = "no-store" } }
end

function M.stream(n)
  local sum = 0
  for v in coroutine.wrap(function() for i = 1, n do coroutine.yield(i) end end) do
    sum = sum + v
  end
  return sum
end

-- callbacks creates closures for one use each, as handlers often do.
function M.callbacks(req)
  local seen = {}
  local ok, err = pcall(function()
    if req.method ~= "GET" then error("method") end
    seen.user = req.user.name or "anonymous"
  end)
  table.sort(req.scopes, function(a, b) return #a < #b end)
  local path = req.path:gsub("%d+", function(id)
    seen.id = tonumber(id)
    return ":id"
  end)
  return ok, path
end

function M.loop(n)
  local s = 0
  for i = 1, n do s = s + i % 7 end
  return s
end

return M
`

// loadEmbedModule runs embedScript in v and returns the module it returns.
func loadEmbedModule(b *testing.B, v *vm.VM) vm.LuaTable {
	b.Helper()
	res, err := v.Run(compileScript(b, "embed", embedScript))
	if err != nil {
		b.Fatal(err)
	}
	return res[0].AsTable()
}

func embedFunc(b *testing.B, name string) (*vm.VM, vm.Value) {
	b.Helper()
	v := newVM()
	return v, loadEmbedModule(b, v).Get(vm.NewString(name))
}

func mustCall(b *testing.B, v *vm.VM, fn vm.Value, args ...vm.Value) []vm.Value {
	res, err := v.ProtectedCall(fn, args)
	if err != nil {
		b.Fatal(err)
	}
	return res
}

func BenchmarkEmbedNewVM(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		vm.New()
	}
}

func BenchmarkEmbedNewVMStdlib(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		v := newVM()
		v.Close(context.Background())
	}
}

func BenchmarkEmbedNewVMStdlibProviders(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		v := vm.New(vm.WithContext(context.Background()))
		v.SetOsProvider(vm.NewDefaultOsProvider())
		v.SetTimeProvider(vm.NewDefaultTimeProvider())
		v.SetDebugProvider(vm.NewDefaultDebugProvider())
		stdlib.Open(v)
		v.Close(context.Background())
	}
}

func BenchmarkEmbedCompile(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(embedScript)))
	for i := 0; i < b.N; i++ {
		block, err := parser.Parse("embed", embedScript)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := compiler.Compile("embed", block); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkEmbedRunModule runs the compiled chunk again on a live VM.
func BenchmarkEmbedRunModule(b *testing.B) {
	v := newVM()
	proto := compileScript(b, "embed", embedScript)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := v.Run(proto); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkEmbedColdRequest is a service that isolates every request in a VM
// of its own, sharing only the compiled chunk.
func BenchmarkEmbedColdRequest(b *testing.B) {
	proto := compileScript(b, "embed", embedScript)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v := newVM()
		res, err := v.Run(proto)
		if err != nil {
			b.Fatal(err)
		}
		fn := res[0].AsTable().Get(vm.NewString("authorize"))
		mustCall(b, v, fn, vm.NewTable(embedRequest()))
		v.Close(context.Background())
	}
}

func BenchmarkEmbedCall(b *testing.B) {
	v, fn := embedFunc(b, "add")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mustCall(b, v, fn, vm.NewInt(int64(i)), vm.NewInt(2))
	}
}

// embedRequest marshals a request into Lua tables.
func embedRequest() *vm.Table {
	user := vm.NewEmptyTable()
	user.SetString("name", vm.NewString("alice"))
	user.SetString("role", vm.NewString("reader"))
	user.SetString("tenant", vm.NewString("acme"))

	scopes := vm.NewEmptyTable()
	scopes.SetInt(1, vm.NewString("/public/"))
	scopes.SetInt(2, vm.NewString("/v1/orders/"))
	scopes.SetInt(3, vm.NewString("/v1/items/"))

	headers := vm.NewEmptyTable()
	for _, k := range [...]string{
		"accept", "accept-encoding", "accept-language", "authorization",
		"content-length", "content-type", "host", "user-agent",
		"x-forwarded-for", "x-request-id",
	} {
		headers.SetString(k, vm.NewString("value of "+k))
	}

	req := vm.NewEmptyTable()
	req.SetString("method", vm.NewString("GET"))
	req.SetString("path", vm.NewString("/v1/items/42"))
	req.SetString("remote_addr", vm.NewString("10.0.0.1:4242"))
	req.SetString("tls", vm.NewBool(true))
	req.SetString("user", vm.NewTable(user))
	req.SetString("scopes", vm.NewTable(scopes))
	req.SetString("headers", vm.NewTable(headers))
	return req
}

func BenchmarkEmbedMarshalRequest(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		embedRequest()
	}
}

func BenchmarkEmbedAuthorize(b *testing.B) {
	v, fn := embedFunc(b, "authorize")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mustCall(b, v, fn, vm.NewTable(embedRequest()))
	}
}

func BenchmarkEmbedCallbacks(b *testing.B) {
	v, fn := embedFunc(b, "callbacks")
	req := vm.NewTable(embedRequest())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mustCall(b, v, fn, req)
	}
}

// BenchmarkEmbedReadResult reads a table a Lua function returned.
func BenchmarkEmbedReadResult(b *testing.B) {
	v, fn := embedFunc(b, "build")
	b.ReportAllocs()
	b.ResetTimer()
	n := 0
	for i := 0; i < b.N; i++ {
		t := mustCall(b, v, fn, vm.NewInt(int64(i)))[0].AsTable().(*vm.Table)
		for k, val := t.MustNext(vm.Nil); !k.IsNil(); k, val = t.MustNext(k) {
			n += len(k.AsString())
			if val.IsString() {
				n += len(val.AsString())
			}
		}
	}
	_ = n
}

// BenchmarkEmbedCallDeadline gives every request a deadline of its own.
func BenchmarkEmbedCallDeadline(b *testing.B) {
	v, fn := embedFunc(b, "loop")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		v.SetContext(ctx)
		mustCall(b, v, fn, vm.NewInt(1000))
		cancel()
	}
}

// BenchmarkEmbedCoroutine creates a coroutine per request, resumes it to
// completion and drops it.
func BenchmarkEmbedCoroutine(b *testing.B) {
	v, fn := embedFunc(b, "stream")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mustCall(b, v, fn, vm.NewInt(3))
	}
}

func BenchmarkEmbedCoroutineDeadline(b *testing.B) {
	v, fn := embedFunc(b, "stream")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		v.SetContext(ctx)
		mustCall(b, v, fn, vm.NewInt(3))
		cancel()
	}
}
