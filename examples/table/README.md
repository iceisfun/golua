# Table Example

Demonstrates the `LuaTable` interface and deterministic table iteration.

## LuaTable Interface

```go
type LuaTable interface {
    Get(key Value) Value
    // Set assigns val to key (Nil val removes it). Errors on an invalid key (nil/NaN).
    Set(key Value, val Value) error
    // Delete removes key. Errors on an invalid key (nil/NaN).
    Delete(key Value) error
    // Next returns the pair after key (pass Nil for the first). Returns (Nil, Nil, nil) at the end.
    Next(key Value) (nextKey Value, val Value, err error)
    Len() int
    Metatable() LuaTable
    SetMetatable(mt LuaTable)
    // ... coroutine-thread methods (IsThread, VMRef) omitted
}
```

The mutating methods return an `error` so Go callers can react to invalid keys
without a panic crossing the boundary (see `main.go`, which checks every `Set`).

The default implementation (`*Table`) stores hash keys in an ordered slice, so `Next()` yields them in insertion order as long as no key has been removed. This makes iteration deterministic as long as the table is not modified during traversal.

## Iteration Guarantees

- **Deterministic order**: The same table iterated twice (without modification) produces the same key sequence.
- **Insertion-ordered hash part**: Hash keys appear in the order they were first inserted. After a removal, a new key may take the removed key's place in the order.
- **Array-first traversal**: `Next(nil)` visits the array part (integer keys 1..n) before the hash part.
- **No Go map ordering**: The implementation does not rely on Go's `range map` ordering.

## Important Notes

- **Do not insert while iterating**: Adding new keys during a `Next()` traversal leaves the traversal undefined, as in standard Lua. Assigning to existing keys, including removing them by setting them to nil, is allowed.
- **No implicit thread safety**: Concurrent reads are safe, but concurrent read+write requires external synchronization.
- `Len()` returns the sequence length (the raw `#` operator), not the total number of entries.

## Running

```bash
go run ./examples/table
```
