package vm

import (
	"fmt"
	"runtime"
	"testing"
)

// TestStringStoreLookup checks the string-key store against a plain map over
// names chosen to collide on length, first byte and last byte, the empty
// string included, at every size on both sides of the inline capacity and for
// every constructor hint that picks a different starting storage.
func TestStringStoreLookup(t *testing.T) {
	enableTableDebugChecks(t)
	names := []string{
		"", "a", "b", "aa", "ab", "ba", "bb", "aaa", "aba", "bab", "abb",
		"abca", "abda", "bbca", "\x00", "a\x00", "\x00a", "abcd", "abdd", "acbd",
	}
	for _, hint := range []int{0, 1, 2, 4, 8, 16, 32} {
		for n := 0; n <= len(names); n++ {
			tbl := NewTableWithSize(0, hint)
			for i, s := range names[:n] {
				tbl.SetString(s, NewInt(int64(i)))
			}
			for i, s := range names {
				want := Nil
				if i < n {
					want = NewInt(int64(i))
				}
				if got := tbl.GetString(s); !got.RawEqual(want) {
					t.Fatalf("hint %d, %d keys: [%q] = %s, want %s", hint, n, s, got.String(), want.String())
				}
			}
			checkTable(t, tbl, "after filling")
			// Delete every other key, put them back, and check again: the
			// store must neither lose a neighbour nor bring a key in twice.
			for i := 0; i < n; i += 2 {
				tbl.SetString(names[i], Nil)
			}
			checkTable(t, tbl, "after deleting")
			for i, s := range names[:n] {
				if got := tbl.GetString(s); got.IsNil() != (i%2 == 0) {
					t.Fatalf("hint %d, %d keys: [%q] = %s after deleting", hint, n, s, got.String())
				}
			}
			for i := 0; i < n; i += 2 {
				tbl.SetString(names[i], NewInt(int64(i)))
			}
			checkTable(t, tbl, "after re-inserting")
			wantOrder(t, tbl, names[:n]...)
		}
	}
}

// TestRecordStaysOutOfMap pins what makes a record cheap: up to skInline
// string keys never allocate a Go map, however the table was created. That
// includes a NewTableWithSize hint far above what the table ends up holding.
func TestRecordStaysOutOfMap(t *testing.T) {
	for _, hint := range []int{0, 1, 2, 4, 8, 16, 32, 1000} {
		tbl := NewTableWithSize(0, hint)
		for i := 0; i < skInline; i++ {
			tbl.SetString(fmt.Sprintf("f%d", i), True)
		}
		if tbl.strHash != nil {
			t.Fatalf("hint %d: %d string keys migrated to a map", hint, skInline)
		}
	}
}

// TestMapHintIgnoresOutgrownKeys fills an array back to front, so that its
// indices pass through the hash part and leave a large, empty ordered-keys
// slice behind. That capacity promises nothing about the next key, which must
// not get storage sized for the whole former key list.
func TestMapHintIgnoresOutgrownKeys(t *testing.T) {
	for _, n := range []int{100, 1000, 4096, 100000} {
		for _, c := range []struct {
			name string
			keys []Value
		}{
			{"one string", []Value{NewString("n")}},
			{"boolean", []Value{True}},
			{"negative integer", []Value{NewInt(-1)}},
			{"strings past the inline store", nil},
		} {
			tbl := NewEmptyTable()
			for i := n; i >= 1; i-- {
				tbl.SetInt(i, True)
			}
			if len(tbl.keys) != 0 || cap(tbl.keys) == 0 {
				t.Fatalf("n=%d: ordered keys len %d cap %d; the fill no longer leaves an emptied slice", n, len(tbl.keys), cap(tbl.keys))
			}
			keys := c.keys
			if keys == nil {
				for i := 0; i <= skInline; i++ {
					keys = append(keys, NewString(fmt.Sprintf("f%d", i)))
				}
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for _, k := range keys {
				tbl.MustSet(k, True)
			}
			runtime.ReadMemStats(&after)
			if got := after.TotalAlloc - before.TotalAlloc; got > 16<<10 {
				t.Errorf("n=%d, %s: storing it allocated %d bytes", n, c.name, got)
			}
		}
	}
}
