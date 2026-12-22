# check — Lua Diagnostics for Editor Integration

The `check` package parses partial/incomplete Lua source and returns diagnostics
with positions matching Monaco's 1-based `IMarkerData` interface.

## Usage

```go
import "github.com/iceisfun/golua/check"

result := check.Check("editor.lua", sourceText)

// result.Block is never nil — it contains the partial AST
// (everything that parsed successfully before the first error).
for _, d := range result.Diagnostics {
    fmt.Printf("Line %d, Col %d: %s\n",
        d.StartLineNumber, d.StartColumn, d.Message)
}
```

## Monaco Integration

Diagnostics map directly to Monaco's `IMarkerData`:

```typescript
const markers = diagnostics.map(d => ({
    severity: d.severity,        // matches monaco.MarkerSeverity
    message:  d.message,
    startLineNumber: d.startLineNumber,
    startColumn:     d.startColumn,
    endLineNumber:   d.endLineNumber,
    endColumn:       d.endColumn,
}));
monaco.editor.setModelMarkers(model, "lua", markers);
```

## Severity Constants

| Constant       | Value | Monaco equivalent            |
|----------------|-------|------------------------------|
| `check.Hint`   | 1     | `monaco.MarkerSeverity.Hint` |
| `check.Info`   | 2     | `monaco.MarkerSeverity.Info` |
| `check.Warning`| 4     | `monaco.MarkerSeverity.Warning` |
| `check.Error`  | 8     | `monaco.MarkerSeverity.Error` |

## API

### `Check(source, input string) *Result`

Parses `input` as Lua source and returns a `Result`.

- `source` — name used in error messages (e.g. a filename)
- `input` — the Lua source text

### `Result`

```go
type Result struct {
    Block       *ast.Block   // partial AST, never nil
    Diagnostics []Diagnostic // list of diagnostics
}

func (r *Result) HasErrors() bool
```

### `Diagnostic`

```go
type Diagnostic struct {
    Severity        int    // Hint, Info, Warning, or Error
    Code            string // stable identifier of the problem class
    Message         string // human-readable error message
    StartLineNumber int    // 1-based line
    StartColumn     int    // 1-based column
    EndLineNumber   int    // 1-based line
    EndColumn       int    // 1-based column
}
```

`Code` does not change when a message is reworded. The values are the `Code*`
constants of the package, such as `check.CodeUnexpectedSymbol`
(`"unexpected-symbol"`), with `check.CodeSyntaxError` as the fallback.

## Limitations

- **Line-level recovery** — after an error, `Check` blanks the source up to and
  including the error line and parses the rest, so it reports at most one error
  per line and at most ten in total. When the blanked line opened a block, a
  later line can produce a follow-up error.
- **Approximate spans** — a diagnostic covers the token named in the message, the
  string or comment that an error is in, up to that error, or one column. It
  never spans lines.
- **Syntax only** — errors found by the compiler, such as a `goto` without a
  visible label, are not reported.
- **Error severity only** — only `Error` severity is currently produced (no
  warnings or hints yet).
