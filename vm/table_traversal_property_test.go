package vm

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

// travModel drives a table with random operations next to a plain map. Between
// traversals anything goes. During one only what Lua permits is done:
// assigning to fields that exist, clearing any field, and traversing the table
// some more.
type travModel struct {
	t    *testing.T
	rng  *rand.Rand
	tbl  *Table
	want map[any]int64 // by hashKey
	pool []Value
	next int64
	log  []string
}

func (m *travModel) fail(format string, args ...any) {
	m.t.Helper()
	m.t.Fatalf("%s\nhistory: %v\nkeys: %v", fmt.Sprintf(format, args...), m.log, m.tbl.keys)
}

func (m *travModel) set(k Value, clear bool) {
	v := Nil
	if clear {
		delete(m.want, hashKey(k))
	} else {
		m.next++
		m.want[hashKey(k)] = m.next
		v = NewInt(m.next)
	}
	m.log = append(m.log, fmt.Sprintf("%v=%v", k, v))
	if k.IsInt() {
		switch m.rng.Intn(3) {
		case 0:
			m.tbl.SetInt(int(k.AsInt()), v)
			return
		case 1:
			k = NewFloat(float64(k.AsInt()))
		}
	} else if k.IsString() && m.rng.Intn(2) == 0 {
		m.tbl.SetString(k.AsString(), v)
		return
	}
	m.tbl.MustSet(k, v)
}

// anyKey returns a random key of the table, or Nil if it is empty.
func (m *travModel) anyKey() Value {
	start := m.rng.Intn(len(m.pool))
	for i := range m.pool {
		k := m.pool[(start+i)%len(m.pool)]
		if _, ok := m.want[hashKey(k)]; ok {
			return k
		}
	}
	return Nil
}

func (m *travModel) check() {
	m.t.Helper()
	if err := m.tbl.checkInvariants(); err != nil {
		m.fail("%v", err)
	}
	for _, k := range m.pool {
		n, ok := m.want[hashKey(k)]
		if v := m.tbl.Get(k); v.IsNil() == ok || ok && v.AsInt() != n {
			m.fail("t[%v] = %v, want %d (present: %v)", k, v, n, ok)
		}
	}
}

// build performs unrestricted operations.
func (m *travModel) build() {
	for n := m.rng.Intn(30); n > 0; n-- {
		switch r := m.rng.Intn(40); {
		case r == 0 && m.tbl.weakBackend() == nil:
			n := m.rng.Intn(12)
			m.log = append(m.log, fmt.Sprintf("EnsureArraySize(%d)", n))
			m.tbl.EnsureArraySize(n)
		case r == 1 && m.tbl.weakBackend() == nil:
			m.log = append(m.log, "ShrinkArray")
			m.tbl.ShrinkArray()
		case r == 2: // a traversal left early, or a peek
			k := Nil
			for s := m.rng.Intn(8); s >= 0; s-- {
				if k, _ = m.tbl.MustNext(k); k.IsNil() {
					break
				}
			}
			m.log = append(m.log, "peek")
		case r == 3: // a run of consecutive indices, up or down
			from, step := 1+m.rng.Intn(4), 1
			to := from + m.rng.Intn(20)
			if m.rng.Intn(2) == 0 {
				from, to, step = to, from, -1
			}
			clear := m.rng.Intn(2) == 0
			for i := from; i != to+step; i += step {
				m.set(NewInt(int64(i)), clear)
			}
		default:
			m.set(m.pool[m.rng.Intn(len(m.pool))], r%3 == 0)
		}
	}
	m.check()
}

// traverse visits the table, mutating it as policy says, and checks that every
// key that stays is visited, and none twice.
func (m *travModel) traverse(depth, policy int) {
	start := make(map[any]bool, len(m.want))
	for k := range m.want {
		start[k] = true
	}
	m.log = append(m.log, fmt.Sprintf("traverse(%d,%d){", depth, policy))
	seen := map[any]bool{}
	k := Nil
	for {
		nk, v, err := m.tbl.Next(k)
		if err != nil {
			m.fail("next(%v): %v", k, err)
		}
		k = nk
		if k.IsNil() {
			break
		}
		m.log = append(m.log, fmt.Sprintf("@%v", k))
		if k.IsFloat() && k.AsFloat() != 1.5 {
			k = NewInt(int64(k.AsFloat())) // weak tables keep 2.0 as it is
		}
		if n, ok := m.want[hashKey(k)]; !ok || v.AsInt() != n {
			m.fail("next returned %v, %v, want value %d (present: %v)", k, v, n, ok)
		}
		if seen[hashKey(k)] {
			m.fail("key %v visited twice", k)
		}
		seen[hashKey(k)] = true

		switch policy {
		case 0:
			m.set(k, false)
		case 1:
			m.set(k, true)
		default:
			for n := m.rng.Intn(4); n > 0; n-- {
				switch r := m.rng.Intn(12); {
				case r < 3:
					m.set(m.pool[m.rng.Intn(len(m.pool))], true)
				case r < 4:
					if _, ok := m.want[hashKey(k)]; ok {
						m.set(k, true)
					}
				case r < 9:
					if e := m.anyKey(); !e.IsNil() {
						m.set(e, false)
					}
				case r < 10:
					if e := m.anyKey(); !e.IsNil() {
						if _, _, err := m.tbl.Next(e); err != nil {
							m.fail("next(%v): %v", e, err)
						}
						m.log = append(m.log, fmt.Sprintf("next(%v)", e))
					}
				case r < 11 && depth < 2:
					m.traverse(depth+1, m.rng.Intn(4))
				}
			}
		}
		if depth > 0 && m.rng.Intn(10) == 0 {
			m.log = append(m.log, "break}")
			return
		}
	}
	m.log = append(m.log, "}")
	for e := range m.want {
		if !start[e] {
			m.fail("test bug: key %v was added", e)
		}
		if !seen[e] {
			m.fail("key %v was not visited", e)
		}
	}
	if policy == 1 {
		if e, _ := m.tbl.MustNext(Nil); !e.IsNil() {
			m.fail("key %v left after clearing all", e)
		}
	}
	m.check()
}

// Whatever a table went through before, a traversal visits every key exactly
// once, as long as the traversal itself is only accompanied by operations that
// Lua permits.
func TestTraversalProperty(t *testing.T) {
	enableTableDebugChecks(t)
	var pool []Value
	for i := -1; i <= 14; i++ {
		pool = append(pool, NewInt(int64(i)))
	}
	for i := 0; i < 15; i++ {
		pool = append(pool, NewString(fmt.Sprintf("s%d", i)))
	}
	for i := 15; i <= 24; i++ {
		pool = append(pool, NewInt(int64(i)))
	}
	pool = append(pool, NewInt(1<<40), NewFloat(1.5), True, False, NewTable(NewEmptyTable()), NewTable(NewEmptyTable()))

	seeds := 6000
	if testing.Short() {
		seeds = 600
	}
	for _, thr := range []int{deadIndexThreshold, 0} {
		for _, mode := range []struct{ weak, lazy bool }{{false, false}, {false, true}, {true, false}} {
			weak := mode.weak
			t.Run(fmt.Sprintf("threshold=%d/weak=%v/lazy=%v", thr, weak, mode.lazy), func(t *testing.T) {
				withDeadIndexThreshold(t, thr)
				if mode.lazy {
					withShortKeys(t, 0)
				}
				for seed := 0; seed < seeds; seed++ {
					rng := rand.New(rand.NewSource(int64(seed)))
					m := &travModel{t: t, rng: rng, tbl: NewEmptyTable(), want: map[any]int64{}}
					// Few integer keys, integers and some strings, or all.
					m.pool = pool[:[]int{8, 20, len(pool)}[rng.Intn(3)]]
					if rng.Intn(2) == 0 {
						m.tbl = NewTableWithSize(rng.Intn(10), rng.Intn(16))
					}
					m.log = append(m.log, fmt.Sprintf("seed %d", seed))
					for round := 0; round < 4; round++ {
						if weak {
							mode := []string{"", "k", "v", "kv"}[rng.Intn(4)]
							mt := NewEmptyTable()
							mt.SetString("__mode", NewString(mode))
							m.tbl.SetMetatable(mt)
							m.log = append(m.log, "mode "+mode)
						}
						m.build()
						m.traverse(0, rng.Intn(6))
					}
				}
			})
		}
	}
}

// Popping a table whose hash part holds tombstones for the popped indices must
// not search the hash part once per element.
func TestPopOverIndexTombstonesIsLinear(t *testing.T) {
	const n = 100_000
	tbl := NewEmptyTable()
	for i := 0; i < n; i++ {
		tbl.MustSet(NewFloat(float64(i)+0.5), True)
	}
	for i := 2; i <= n; i += 100 { // too sparse for the array part
		tbl.SetInt(i, True)
	}
	for i := 2; i <= n; i += 100 {
		tbl.SetInt(i, Nil)
	}
	for i := 1; i <= n; i++ {
		tbl.SetInt(i, True)
	}
	if tbl.deadKeys != n/100 {
		t.Fatalf("%d tombstones, want %d", tbl.deadKeys, n/100)
	}
	scans := 0
	for i := n; i >= 1; i-- {
		low := tbl.lowTomb
		tbl.SetInt(i, Nil)
		if tbl.lowTomb != low {
			scans++
		}
	}
	if scans > 1 || tbl.lowTomb != 0 {
		t.Errorf("%d scans, lowTomb = %d; want one scan that leaves no index tombstone", scans, tbl.lowTomb)
	}
}

// withShortKeys sets shortKeys for one test: 0 leaves the slots of moved
// keys behind until dropping them pays, a huge value never does.
func withShortKeys(t *testing.T, n int) {
	t.Helper()
	old := shortKeys
	shortKeys = n
	t.Cleanup(func() { shortKeys = old })
}

// Integer keys that move from the hash part to the array part, however many at
// a time and whatever else the hash part holds, must not cost a search of the
// ordered keys each.
func TestMovingKeysToArrayIsLinear(t *testing.T) {
	strs := make([]Value, 80_000)
	for i := range strs {
		strs[i] = NewString(fmt.Sprintf("k%d", i))
	}
	set := func(tbl *Table, from, to, step int) {
		for i := from; i != to; i += step {
			tbl.SetInt(i, True)
		}
	}
	// Each fills the indices 1..n; n is a multiple of 100.
	fills := []struct {
		name string
		fill func(tbl *Table, n int)
	}{
		{"back to front", func(tbl *Table, n int) { set(tbl, n, 0, -1) }},
		{"blocks back to front", func(tbl *Table, n int) {
			for b := n - 100; b >= 0; b -= 100 {
				set(tbl, b+1, b+101, 1)
			}
		}},
		{"even then odd", func(tbl *Table, n int) {
			set(tbl, 2, n+2, 2)
			set(tbl, 1, n+1, 2)
		}},
		{"even down then odd up", func(tbl *Table, n int) {
			set(tbl, n, 0, -2)
			set(tbl, 1, n+1, 2)
		}},
		{"swapped pairs", func(tbl *Table, n int) {
			for i := 1; i <= n; i += 2 {
				tbl.SetInt(i+1, True)
				tbl.SetInt(i, True)
			}
		}},
		{"index cleared before the array part reaches it", func(tbl *Table, n int) {
			for i := 0; i < 40; i++ {
				tbl.SetString(fmt.Sprintf("f%d", i), True)
			}
			tbl.SetInt(2, True)
			tbl.SetString("w", True)
			tbl.SetInt(1, True)
			for i := 3; i <= n; i += 2 {
				tbl.SetInt(i+1, True)
				tbl.SetInt(i+1, Nil)
				tbl.SetInt(i, True)
				tbl.SetInt(i+1, True)
			}
			for i := 0; i < 40; i++ {
				tbl.SetString(fmt.Sprintf("f%d", i), Nil)
			}
			tbl.SetString("w", Nil)
		}},
		{"EnsureArraySize", func(tbl *Table, n int) {
			set(tbl, 2*n, 0, -2) // half full, so not moved yet
			tbl.EnsureArraySize(2 * n)
			set(tbl, 1, n+1, 2)
		}},
	}
	for _, f := range fills {
		for _, fields := range []bool{false, true} {
			if fields && strings.HasPrefix(f.name, "index cleared") {
				continue // finding the cleared slot takes a search through the fields
			}
			t.Run(fmt.Sprintf("%s/fields=%v", f.name, fields), func(t *testing.T) {
				run := func(n int) time.Duration {
					tbl := NewEmptyTable()
					if fields {
						for _, s := range strs[:n] {
							tbl.MustSet(s, True)
						}
					}
					start := time.Now()
					f.fill(tbl, n)
					d := time.Since(start)
					if tbl.Len() < n || len(tbl.intHash) != 0 {
						t.Fatalf("n=%d: length %d, %d integer keys in the hash part", n, tbl.Len(), len(tbl.intHash))
					}
					live := len(tbl.strHash) + len(tbl.sstr)
					if want := map[bool]int{true: n}[fields]; live != want {
						t.Fatalf("n=%d: %d live keys in the hash part, want %d", n, live, want)
					}
					if len(tbl.keys) > 2*live+50 {
						t.Fatalf("n=%d: %d ordered keys for %d live ones", n, len(tbl.keys), live)
					}
					return d
				}
				small, large := run(20_000), run(80_000)
				if large > 8*small+100*time.Millisecond {
					t.Errorf("superlinear: 20k keys %v, 80k keys %v", small, large)
				}
			})
		}
	}
}

// Dropping the slots of moved keys late must not show in the order of the keys
// that remain, nor in that of keys added in between.
func TestMovingKeysToArrayKeepsOrder(t *testing.T) {
	enableTableDebugChecks(t)
	run := func(seed int64, minKeys, threshold int) string {
		withShortKeys(t, minKeys)
		withDeadIndexThreshold(t, threshold)
		rng := rand.New(rand.NewSource(seed))
		tbl := NewEmptyTable()
		for op := 0; op < 120; op++ {
			switch r := rng.Intn(10); {
			case r < 6:
				tbl.SetInt(1+rng.Intn(60), True)
			case r < 9:
				tbl.SetString(fmt.Sprintf("s%d", rng.Intn(40)), True)
			default:
				tbl.SetString(fmt.Sprintf("s%d", rng.Intn(40)), Nil)
			}
			checkTable(t, tbl, fmt.Sprintf("seed %d op %d", seed, op))
		}
		order := fmt.Sprint(keyOrder(t, tbl))
		n := 0
		tbl.ForEach(func(k, v Value) bool { n++; return true })
		if want := len(tbl.array) + len(tbl.intHash) + len(tbl.strHash) + len(tbl.sstr); n > want {
			t.Fatalf("seed %d: ForEach visited %d of %d keys", seed, n, want)
		}
		return order
	}
	for seed := int64(0); seed < 500; seed++ {
		want := run(seed, 1<<30, 1<<30)
		for _, thr := range []int{0, 1 << 30} {
			if got := run(seed, 0, thr); got != want {
				t.Fatalf("seed %d, threshold %d:\n got %s\nwant %s", seed, thr, got, want)
			}
		}
	}
}

// withMovedSlots returns a table whose ordered keys start with the slots of n
// moved keys, followed by those of 2n strings.
func withMovedSlots(t *testing.T, n int) *Table {
	t.Helper()
	tbl := NewEmptyTable()
	for i := 1; i <= n; i++ {
		tbl.SetInt(2*i, True)
	}
	for i := 0; i < 2*n; i++ {
		tbl.SetString(fmt.Sprintf("s%d", i), True)
	}
	for i := 0; i < n-1; i++ {
		tbl.SetInt(2*i+1, True)
	}
	if m := tbl.movedSlots(); m == nil || len(m.keys) != n-1 {
		t.Fatalf("test bug: want %d slots of moved keys", n-1)
	}
	return tbl
}

// Slots of moved keys must not be searched through over and over, neither for a
// tombstone nor for the first key of the hash part.
func TestMovedSlotsAreNotSearchedRepeatedly(t *testing.T) {
	const n = 20_000
	t.Run("new keys", func(t *testing.T) {
		tbl := withMovedSlots(t, n)
		tbl.SetString("s0", Nil)
		start := time.Now()
		for i := 0; i < 20_000; i++ {
			tbl.SetString("s0", True)
			tbl.SetString("s0", Nil)
		}
		if d := time.Since(start); d > 2*time.Second || tbl.movedSlots() != nil {
			t.Errorf("took %v, slots of moved keys left: %v", d, tbl.movedSlots() != nil)
		}
	})
	t.Run("next", func(t *testing.T) {
		tbl := withMovedSlots(t, n)
		last := NewInt(int64(tbl.Len()))
		start := time.Now()
		for i := 0; i < 20_000; i++ {
			if k, _ := tbl.MustNext(last); !k.IsInt() {
				t.Fatalf("next after the array part = %v", k)
			}
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("took %v", d)
		}
	})
}

// The callback of ForEach may store new integer keys, or shrink the array part.
// Whatever that does to the slots of the other keys, each of them is visited
// once.
func TestForEachVisitsEveryKeyWhenSlotsShift(t *testing.T) {
	enableTableDebugChecks(t)
	for _, size := range []int{4, 8, 12, 15, 40, 100} {
		for odds := 0; odds < 2*size; odds++ {
			for name, mutate := range map[string]func(tbl *Table, n int){
				"one integer": func(tbl *Table, n int) {
					if n == 1 {
						tbl.SetInt(2*odds+1, True)
					}
				},
				"integers": func(tbl *Table, n int) {
					if n <= size {
						tbl.SetInt(2*(odds+n)-1, True)
					}
				},
				"downward": func(tbl *Table, n int) {
					if n <= size {
						tbl.SetInt(8*size-n, True)
					}
				},
				"pop": func(tbl *Table, n int) {
					if l := tbl.Len(); l > 0 {
						tbl.SetInt(l, Nil)
					}
				},
				"integer and field": func(tbl *Table, n int) {
					if n <= size {
						tbl.SetInt(2*(odds+n)-1, True)
						tbl.SetString(fmt.Sprintf("new%d", n), True)
					}
				},
			} {
				tbl := NewEmptyTable()
				for i := 1; i <= 2*size; i++ {
					tbl.SetInt(2*i, True)
				}
				for i := 0; i < size; i++ {
					tbl.SetString(fmt.Sprintf("s%d", i), True)
				}
				for i := 0; i < odds; i++ {
					tbl.SetInt(2*i+1, True)
				}
				seen := map[string]int{}
				n := 0
				tbl.ForEach(func(k, v Value) bool {
					if k.IsString() {
						seen[k.AsString()]++
						n++
						mutate(tbl, n)
					}
					return true
				})
				for i := 0; i < size; i++ {
					if c := seen[fmt.Sprintf("s%d", i)]; c != 1 {
						t.Fatalf("size %d, odds %d, %s: s%d visited %d times", size, odds, name, i, c)
					}
				}
				checkTable(t, tbl, name)
			}
		}
	}
}

// A ForEach keeps the array of ordered keys it reads intact, but no longer than
// it runs: the inline one of a small table would pin the keys in it.
func TestForEachReleasesOldKeys(t *testing.T) {
	for _, leave := range []string{"end", "stop", "panic"} {
		tbl := NewTableWithSize(0, 2)
		tbl.SetString("a", True)
		tbl.SetInt(100, True) // a key that could move: the walk registers
		inline := tbl.keys
		n := 0
		func() {
			defer func() { recover() }()
			tbl.ForEach(func(k, v Value) bool {
				tbl.ForEach(func(k, v Value) bool {
					if n++; n <= 3 {
						tbl.SetString(fmt.Sprintf("n%d", n), True)
					}
					return n < 3
				})
				if inline[0].IsNil() {
					t.Errorf("%s: the inner ForEach cleared what the outer one reads", leave)
				}
				if leave == "panic" {
					panic("x")
				}
				return leave == "end"
			})
		}()
		if tbl.isWalked() || !inline[0].IsNil() || !inline[1].IsNil() {
			t.Errorf("%s: walked = %v, inline keys = %v", leave, tbl.isWalked(), inline)
		}
	}
}

// A ForEach over keys that cannot move leaves the table alone, so that
// goroutines sharing it do not contend; and it still sees what its callback adds.
func TestForEachOverFieldsDoesNotRegister(t *testing.T) {
	tbl := NewEmptyTable()
	tbl.SetString("a", True)
	tbl.SetString("b", True)
	n := 0
	tbl.ForEach(func(k, v Value) bool {
		if tbl.isWalked() {
			t.Fatal("registered as a walker")
		}
		if n++; n <= 20 {
			tbl.SetString(fmt.Sprintf("n%d", n), True)
		}
		return true
	})
	if n != 22 {
		t.Fatalf("visited %d keys, want 22", n)
	}
}

// Clearing an array element drops the slots that moved keys still hold, which
// shifts the fields after them.
func TestForEachVisitsFieldsWhenMovedSlotsDrop(t *testing.T) {
	enableTableDebugChecks(t)
	tbl := NewEmptyTable()
	for i := 0; i < 40; i++ {
		tbl.SetString(fmt.Sprintf("a%d", i), True)
	}
	tbl.SetInt(2, True)
	for i := 0; i < 10; i++ {
		tbl.SetString(fmt.Sprintf("b%d", i), True)
	}
	tbl.SetInt(1, True) // 2 moves to the array part, its slot stays
	if tbl.movedSlots() == nil {
		t.Fatal("no moved slot pending")
	}
	seen := map[string]int{}
	tbl.ForEach(func(k, v Value) bool {
		if k.IsString() {
			seen[k.AsString()]++
			if k.AsString() == "b3" {
				tbl.SetInt(2, Nil)
			}
		}
		return true
	})
	if len(seen) != 50 {
		t.Fatalf("visited %d of 50 fields", len(seen))
	}
	checkTable(t, tbl, "moved slots dropped")
}

// The key list may become short in the middle of a migration, when slots of
// moved keys are pending already.
func TestMovingKeysShortensKeyList(t *testing.T) {
	enableTableDebugChecks(t)
	tbl := NewEmptyTable()
	tbl.SetInt(2, True)
	tbl.SetInt(14, True)
	for i := 0; i < 22; i++ {
		tbl.SetString(fmt.Sprintf("s%d", i), True)
	}
	tbl.SetInt(4, True)
	for i := 13; i >= 5; i-- {
		tbl.SetInt(i, True)
	}
	tbl.SetInt(1, True)
	if len(tbl.keys) <= shortKeys || tbl.movedSlots() == nil {
		t.Fatalf("test bug: %d ordered keys", len(tbl.keys))
	}
	tbl.SetInt(3, True)
	checkTable(t, tbl, "after the migration")
	if len(tbl.array) != 14 || len(tbl.keys) != 22 || tbl.deadKeys != 0 {
		t.Errorf("array part %d, ordered keys %d, tombstones %d; want 14, 22, 0", len(tbl.array), len(tbl.keys), tbl.deadKeys)
	}
}
