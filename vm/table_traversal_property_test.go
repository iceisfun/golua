package vm

import (
	"fmt"
	"math/rand"
	"testing"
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
		for _, weak := range []bool{false, true} {
			t.Run(fmt.Sprintf("threshold=%d/weak=%v", thr, weak), func(t *testing.T) {
				withDeadIndexThreshold(t, thr)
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
