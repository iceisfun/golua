# check — Lua Diagnostics for Editor Integration

The `check` package parses partial/incomplete Lua source and returns diagnostics
with positions matching Monaco's 1-based `IMarkerData` interface.

## Usage

```go
import "github.com/iceisfun/golua/v2/check"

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
    code:     d.code,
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
    Diagnostics []Diagnostic // list of diagnostics, at most 10
}

func (r *Result) HasErrors() bool
```

### `Diagnostic`

```go
type Diagnostic struct {
    Severity        int    `json:"severity"`        // Hint, Info, Warning, or Error
    Code            string `json:"code,omitempty"`  // stable identifier, e.g. "unexpected-symbol"
    Message         string `json:"message"`         // human-readable error message
    StartLineNumber int    `json:"startLineNumber"` // 1-based line
    StartColumn     int    `json:"startColumn"`     // 1-based column, in characters
    EndLineNumber   int    `json:"endLineNumber"`   // 1-based line
    EndColumn       int    `json:"endColumn"`       // 1-based column, exclusive
}
```

`Code` names the class of the problem and stays the same when the wording of
`Message` changes, so an editor can group, filter or link diagnostics by it. The
`check.Code...` constants list the values.

## Error Recovery

The parser stops at the first syntax error. To report more than one, `Check`
blanks the source up to and including the line of the error and parses the rest,
until that succeeds or there are 10 diagnostics. Blanking the opening line of a
multi-line construct can produce a follow-up error on a later line.
`Result.Block` always comes from the first parse.

## Limitations

- **Approximate spans** — a diagnostic covers the offending token, or one column
  when its width is unknown. An error inside a string, or an unfinished long
  comment, is covered from the opening delimiter to where scanning stopped, which
  can be on a later line.
- **Error severity only** — only `Error` severity is currently produced (no
  warnings or hints yet).
