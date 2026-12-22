# load-stack-overflow-traceback

## What

When `load()` is given a chunk whose nesting depth exceeds the parser's
recursion limit, the parse fails with `"C stack overflow"`. Reference Lua, when
`load()` is called **directly** (not through `pcall`), bakes a **stack
traceback** into the error-message string that `load` returns:

```
nil   C stack overflow
      stack traceback:
          [C]: in global 'load'
          ...: in main chunk
          [C]: in ?
```

golua returns just `nil, "C stack overflow"`. Under `pcall(load, chunk)` even
reference returns the clean message, so the two agree there.

## Why this won't change

The traceback appears because reference's protected parser runs the default
message handler on the C-stack-overflow path. Reproducing it would mean
threading an error-handler/traceback through golua's parser's overflow path —
disproportionate machinery for a cosmetic difference, and golua's message is
arguably cleaner (a traceback inside a *returned* error string is unusual). The
error itself — `nil, "C stack overflow"` — is identical; only the appended
traceback differs.

## Related compiler-limit diagnostic divergences (same spirit)

These are also message-level only and not planned for change:

- **Near-token at a limit.** At a register/return/upvalue limit, golua and
  reference can name a slightly different `near '<token>'`/`near <eof>`, or golua
  can leave it out (and occasionally cite an adjacent line). Both reject at the
  same limit; only the wording differs.
- **Exact nesting count.** Reference counts parser nesting together with the C
  calls already active, so the depth at which `"C stack overflow"` appears depends
  on where `load` is called. golua counts parser nesting alone. In a `load` from a
  script's main chunk, reference accepts at most 195 nested parentheses and a
  196-target multiple assignment; golua accepts 198 and 200 respectively.

The `compilefuzz` finder in `golua-conformance` normalizes these message tails,
so its corpus stays focused on genuine
accept/reject or wrong-limit divergences.

## Where this lives in the source

- Parser recursion guard: `incDepth` in [`parser/parser.go`](../../parser/parser.go)
  emits `"C stack overflow"` on deep nesting.
- The clean (no-traceback) `load` error surfaces from `stdlib`'s `load` /
  `compiler.Compile` returning the error as a value.
