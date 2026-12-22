# Table Example

Demonstrates the `LuaTable` interface and deterministic table iteration.

## LuaTable Interface

```go
type LuaTable interface {
    Get(key Value) Value
    Set(key Value, val Value) error
    Delete(key Value) error
    Next(key Value) (nextKey Value, val Value, err error)
    Len() int
    Metatable() LuaTable
    SetMetatable(mt LuaTable)
    IsThread() bool // whether this table represents a coroutine thread
    VMRef() *VM     // coroutine VM reference, or nil
}
```

The default implementation (`*Table`) stores hash keys in an ordered slice, so `Next()` yields them in insertion order. This makes iteration deterministic as long as the table is not modified during traversal.

## Iteration Guarantees

- **Deterministic order**: The same table iterated twice (without modification) produces the same key sequence.
- **Insertion-ordered hash part**: Hash keys appear in the order they were first inserted.
- **Array-first traversal**: `Next(nil)` visits the array part (integer keys 1..n) before the hash part.
- **No Go map ordering**: The implementation does not rely on Go's `range map` ordering.

## Important Notes

- **Mutation during iteration**: As in reference Lua, existing keys may be assigned or cleared during a `Next()` traversal, but adding a new key makes the traversal undefined.
- **No implicit thread safety**: Concurrent reads are safe, but concurrent read+write requires external synchronization.
- `Len()` returns the array part length (the `#` operator), not the total number of entries.

## Running

```bash
go run ./examples/table
```
