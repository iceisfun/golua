package vm

import (
	"fmt"
	"math/rand"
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
// includes a table.create hint far above what the table ends up holding.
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

func lowerSparseArrayMin(t *testing.T, n int) {
	old := sparseArrayMin
	sparseArrayMin = n
	t.Cleanup(func() { sparseArrayMin = old })
}

// TestQueueArrayStaysBounded drives queues that never drain through many times
// their size in pushes. The storage must follow the number of live elements,
// not the number of pushes.
func TestQueueArrayStaysBounded(t *testing.T) {
	enableTableDebugChecks(t)
	lowerSparseArrayMin(t, 64)
	for _, viaSet := range []bool{false, true} {
		for _, window := range []int{1, 10, 40, 300} {
			set := func(tbl *Table, i int, v Value) {
				if viaSet {
					tbl.MustSet(NewInt(int64(i)), v)
				} else {
					tbl.SetInt(i, v)
				}
			}
			tbl := NewEmptyTable()
			tbl.SetString("name", True)
			tbl.SetInt(-1, True)
			for i := 1; i <= 20000; i++ {
				set(tbl, i, NewInt(int64(i)))
				if i > window {
					set(tbl, i-window, Nil)
				}
				if c := cap(tbl.array); c > 64+8*window {
					t.Fatalf("window %d: array part has %d slots after %d pushes", window, c, i)
				}
				if n := len(tbl.keys); n > 2*window+8 {
					t.Fatalf("window %d: ordered keys has %d slots after %d pushes", window, n, i)
				}
			}
			checkTable(t, tbl, "after the queue ran")
			for i := 20000 - window + 1; i <= 20000; i++ {
				if v := tbl.GetInt(i); !v.IsInt() || v.AsInt() != int64(i) {
					t.Fatalf("window %d: [%d] = %s", window, i, v.String())
				}
			}
			seen := 0
			tbl.ForEach(func(_, _ Value) bool { seen++; return true })
			if seen != window+2 {
				t.Fatalf("window %d: %d entries, want %d", window, seen, window+2)
			}
		}
	}
}

// TestDemoteKeepsDensePrefix checks that a dense run at the front stays in the
// array part, holes included, when the sparse remainder leaves it.
func TestDemoteKeepsDensePrefix(t *testing.T) {
	enableTableDebugChecks(t)
	lowerSparseArrayMin(t, 256)
	tbl := NewEmptyTable()
	for i := 1; i <= 256; i++ {
		tbl.SetInt(i, NewInt(int64(i)))
	}
	for i := 33; i <= 250; i++ {
		tbl.SetInt(i, Nil)
	}
	tbl.SetInt(5, Nil)
	tbl.SetInt(257, NewInt(257))
	checkTable(t, tbl, "after the append")
	if len(tbl.array) != 32 {
		t.Fatalf("array part has %d slots, want 32", len(tbl.array))
	}
	if n := tbl.Len(); n != 32 {
		t.Fatalf("#t = %d, want 32", n)
	}
	want := 1
	for k, v := tbl.MustNext(Nil); !k.IsNil(); k, v = tbl.MustNext(k) {
		if k.AsInt() != int64(want) || v.AsInt() != int64(want) {
			t.Fatalf("visited %s, want %d", k.String(), want)
		}
		switch want {
		case 4:
			want = 6
		case 32:
			want = 251
		default:
			want++
		}
	}
	if want != 258 {
		t.Fatalf("traversal stopped before %d", want)
	}
}

// TestForEachAcrossDemotion inserts from inside a ForEach callback so that the
// array part moves to the hash part under the walk. Every key that was there
// before and is not deleted must still be visited exactly once, in index order,
// with the value it has at that moment.
func TestForEachAcrossDemotion(t *testing.T) {
	enableTableDebugChecks(t)
	lowerSparseArrayMin(t, 256)
	const n, live = 256, 10
	// The insert happens on visit number at: during the array part's share of
	// the walk, and during the hash part's (the two string keys come last).
	for at := 0; at < live+2; at++ {
		tbl := NewEmptyTable()
		tbl.SetString("a", True)
		tbl.SetString("b", True)
		for i := 1; i <= n; i++ {
			tbl.SetInt(i, NewInt(int64(i)))
		}
		want := []string{}
		for i := 1; i <= n; i++ {
			if i <= n-live {
				tbl.SetInt(i, Nil)
			} else {
				want = append(want, fmt.Sprintf("%d=%d", i, i))
			}
		}
		want = append(want, "a=true", "b=true")
		if at < live-2 {
			// The callback also changes the last index and deletes the one
			// before it, after the move: neither old value may show up.
			want[live-1] = fmt.Sprintf("%d=-1", n)
			want = append(want[:live-2], want[live-1:]...)
		}
		var got []string
		visits := 0
		tbl.ForEach(func(k, v Value) bool {
			if visits == at {
				tbl.SetInt(n+1, True)
				if len(tbl.array) >= n {
					t.Fatal("the insert no longer moves the array part")
				}
				if at < live-2 {
					tbl.SetInt(n, NewInt(-1))
					tbl.SetInt(n-1, Nil)
				}
			}
			visits++
			// Whether the new key itself is visited is unspecified.
			if !k.IsInt() || k.AsInt() != n+1 {
				got = append(got, k.String()+"="+v.String())
			}
			return true
		})
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("insert on visit %d: visited\n%v, want\n%v", at, got, want)
		}
	}
}

// TestTableStorageMoves runs random workloads that push integer keys back and
// forth between the array and hash parts and checks every observable against a
// plain map: values, the border #t reports, and complete traversals, both
// undisturbed and with the mutations the manual allows (overwriting and
// clearing existing fields).
func TestTableStorageMoves(t *testing.T) {
	enableTableDebugChecks(t)
	lowerSparseArrayMin(t, 8)
	demoted := 0
	for seed := int64(0); seed < 400; seed++ {
		rng := rand.New(rand.NewSource(seed))
		tbl := NewEmptyTable()
		model := map[int]int{}
		strs := map[string]int{}
		head, tail, val := 1, 0, 0
		set := func(k, v int) {
			before := len(tbl.array)
			val := Nil
			if v == 0 {
				delete(model, k)
			} else {
				model[k] = v
				val = NewInt(int64(v))
			}
			if rng.Intn(2) == 0 {
				tbl.SetInt(k, val)
			} else {
				tbl.MustSet(NewInt(int64(k)), val)
			}
			if v != 0 && len(tbl.array) < before {
				demoted++
			}
		}
		window := 1 + rng.Intn(20)
		for op := 0; op < 600; op++ {
			val++
			switch r := rng.Intn(20); {
			case r < 9:
				tail++
				set(tail, val)
			case r < 15:
				for tail-head >= window && rng.Intn(8) != 0 {
					set(head, 0)
					head++
				}
			case r < 16:
				// Mostly inside the queue; past its end now and then, which
				// makes the next pushes land on hash-resident keys.
				if rng.Intn(4) == 0 {
					set(rng.Intn(tail+4)-1, val)
				} else {
					set(head+rng.Intn(tail-head+2), val)
				}
			case r < 17:
				set(rng.Intn(tail+4)-1, 0)
			case r < 18:
				s := fmt.Sprintf("s%d", rng.Intn(20))
				if rng.Intn(2) == 0 {
					strs[s] = val
					tbl.SetString(s, NewInt(int64(val)))
				} else {
					delete(strs, s)
					tbl.SetString(s, Nil)
				}
			case r < 19: // pop from the tail
				if tail >= head {
					set(tail, 0)
					tail--
				}
			default:
				mutate := rng.Intn(2) == 0
				seen := map[int]bool{}
				size, nstr := len(model), 0
				for k, _ := tbl.MustNext(Nil); !k.IsNil(); k, _ = tbl.MustNext(k) {
					if k.IsString() {
						nstr++
						continue
					}
					i := int(k.AsInt())
					if seen[i] {
						t.Fatalf("seed %d: visited %d twice", seed, i)
					}
					seen[i] = true
					if mutate {
						switch rng.Intn(3) {
						case 0:
							set(i, 0)
						case 1:
							set(i, val)
						}
					}
				}
				if len(seen) != size || nstr != len(strs) {
					t.Fatalf("seed %d: visited %d+%d entries, want %d+%d", seed, len(seen), nstr, size, len(strs))
				}
			}
			if err := tbl.checkInvariants(); err != nil {
				t.Fatalf("seed %d op %d: %v", seed, op, err)
			}
			if n := tbl.Len(); (n > 0 && model[n] == 0) || model[n+1] != 0 {
				t.Fatalf("seed %d op %d: #t = %d is not a border", seed, op, n)
			}
		}
		for k := -2; k <= tail+4; k++ {
			got := tbl.GetInt(k)
			if want := model[k]; (want == 0) != got.IsNil() || (want != 0 && got.AsInt() != int64(want)) {
				t.Fatalf("seed %d: [%d] = %s, want %d", seed, k, got.String(), want)
			}
		}
		for s, want := range strs {
			if got := tbl.GetString(s); got.AsInt() != int64(want) {
				t.Fatalf("seed %d: [%s] = %s, want %d", seed, s, got.String(), want)
			}
		}
	}
	if demoted < 50 {
		t.Fatalf("only %d moves out of the array part; the workload no longer covers them", demoted)
	}
}
