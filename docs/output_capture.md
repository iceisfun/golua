# Output Capture for Testing

GoLua supports capturing `print()` output for testing, available both from Go and Lua.

## Go API

### Enable Capture

Use `vm.WithCaptureOutput(true)` when creating a VM:

```go
v := vm.New(vm.WithCaptureOutput(true))
stdlib.Open(v)

v.Run(proto)

// Retrieve captured output
lines := v.OutputLines()    // []string of all printed lines
last := v.LastOutput()      // most recent line, or ""
v.ClearOutput()             // reset the buffer
```

### Example: Testing Print Output

```go
func TestMyScript(t *testing.T) {
    v := vm.New(vm.WithCaptureOutput(true))
    stdlib.Open(v)

    block, err := parser.Parse("test", `
        print("hello", "world")
        print(1 + 2)
    `)
    if err != nil {
        t.Fatal(err)
    }
    proto, err := compiler.Compile("test", block)
    if err != nil {
        t.Fatal(err)
    }
    if _, err := v.Run(proto); err != nil {
        t.Fatal(err)
    }

    lines := v.OutputLines()
    if len(lines) != 2 || lines[0] != "hello\tworld" || lines[1] != "3" {
        t.Fatalf("unexpected output: %q", lines)
    }
}
```

Only `print()` is captured, not `warn()` or `io.write()`. If the VM has a [`LuaPrintProvider`](print_provider.md), `print()` goes to that and nothing is captured.

### Coroutine Support

Output capture is automatically inherited by coroutine VMs. Print calls from
inside coroutines are captured in the same buffer as the parent VM.

## Lua API

Two functions are available for inspecting captured output from within Lua:

```lua
-- Get the most recent print() output line
local line = _lastoutput()

-- Get all captured lines as a table
local lines = _outputlines()
for i, line in ipairs(lines) do
    print(i, line)  -- note: this also appends to the buffer
end
```

These are primarily useful for self-checking tests when capture is enabled.
When capture is disabled, `_lastoutput()` returns `""` and `_outputlines()`
returns an empty table.

## Doctest Harness

The test framework includes a doctest harness for validating print output
against inline `-->` directives in Lua source files.

### Directive Format

```lua
-- exact match
print("hello")
--> =hello

print(type(42))
--> =number

-- regex match (prefix ~)
print(tostring({}))
--> ~^table: 0x

-- regex: false + tab + anything + boom
local ok, err = pcall(error, "boom")
print(ok, err)
--> ~false\t.*boom
```

- `--> =text` — exact string match against the output line
- `--> ~pattern` — Go regexp match against the output line
- The text or pattern runs to the end of the line, so a directive cannot carry a trailing comment
- Directives are matched against `print()` output lines in order
- Every output line needs a directive; missing and extra lines both fail the test

### Running Doctests

Doctest files live in `tests/doctest/` and run via:

```bash
go test ./tests/ -run TestDoctest -v
```

The harness reports each directive that does not match. New tests can be staged
in `proposed_tests/` in the repository root, which git ignores, and run with
`-run TestProposed`.
