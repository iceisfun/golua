package vm

import (
	"fmt"
	"math/rand"
	"runtime"
	"testing"
)

// TestWeakKeyTable_SetAtReusedAddress checks that an entry stored without a
// preceding Get survives when its key was allocated at the address of a
// collected key whose entry is still in the table.
func TestWeakKeyTable_SetAtReusedAddress(t *testing.T) {
	for _, mode := range []string{"k", "kv"} {
		t.Run(mode, func(t *testing.T) {
			wt := makeWeakTable(mode)
			const n = 2000
			for round := 0; round < 5; round++ {
				for i := 0; i < n; i++ {
					wt.MustSet(NewTable(NewEmptyTable()), NewInt(-1))
				}
				runtime.GC()
				keep := make([]Value, n)
				for i := range keep {
					keep[i] = NewTable(NewEmptyTable())
					wt.MustSet(keep[i], NewInt(int64(i)))
				}
				lost := 0
				for i, k := range keep {
					if v := wt.Get(k); !v.IsInt() || v.ival() != int64(i) {
						lost++
					}
				}
				if lost > 0 {
					t.Fatalf("round %d: %d of %d entries with live keys lost", round, lost, n)
				}
			}
		})
	}
}

// weakModel drives a weak table with random operations and checks it against
// a record of what must, may and must not be in it. Every collectable key
// carries an id that is never reused, so a key allocated at the address of a
// collected one is still told apart from it.
type weakModel struct {
	t    *testing.T
	rng  *rand.Rand
	wt   *Table
	mode string

	nextID  int64
	held    []*weakModelEntry         // entries whose key the model references
	dropped map[int64]*weakModelEntry // by key id: the key may be collected

	reused int // stores that met the entry of a collected key
}

type weakModelEntry struct {
	id  int64
	key Value // Nil once dropped

	present    bool
	stamp      int64 // identifies the value last stored
	keepValue  Value // strong reference to a collectable value, or Nil
	mayVanish  bool  // value is unreferenced and has been weakly held
	unheldColl bool  // value is collectable and unreferenced by the model
}

func (m *weakModel) weakValues() bool { return m.mode == "v" || m.mode == "kv" }

func (m *weakModel) newKey() *weakModelEntry {
	m.nextID++
	e := &weakModelEntry{id: m.nextID}
	switch m.rng.Intn(8) {
	case 0:
		e.key = NewInt(e.id)
	case 1:
		e.key = NewString(fmt.Sprintf("key%d", e.id))
	case 2:
		e.key = NewUserdataValue(e.id, nil)
	default:
		k := NewEmptyTable()
		k.SetInt(1, NewInt(e.id))
		e.key = NewTable(k)
	}
	return e
}

func weakModelKeyID(t *testing.T, k Value) int64 {
	switch p := k.ptr.(type) {
	case *Table:
		return p.GetInt(1).ival()
	case *Userdata:
		return p.Data.(int64)
	}
	if k.IsInt() {
		return k.ival()
	}
	var id int64
	if _, err := fmt.Sscanf(k.AsString(), "key%d", &id); err != nil {
		t.Fatalf("unexpected key %v", k)
	}
	return id
}

func weakModelStamp(v Value) int64 {
	if p, ok := v.ptr.(*Table); ok {
		return p.GetInt(1).ival()
	}
	return v.ival()
}

// store writes a fresh value under e's key without reading the table first.
func (m *weakModel) store(e *weakModelEntry) {
	m.nextID++
	e.stamp = m.nextID
	e.present = true
	e.keepValue = Nil
	e.unheldColl = false
	v := NewInt(e.stamp)
	if m.rng.Intn(2) == 0 {
		vt := NewEmptyTable()
		vt.SetInt(1, v)
		v = NewTable(vt)
		if m.rng.Intn(3) > 0 {
			e.keepValue = v
		} else {
			e.unheldColl = true
		}
	}
	e.mayVanish = e.unheldColl && m.weakValues()

	if ws := m.wt.weakBackend(); ws != nil {
		ws.mu.Lock()
		if idx, ok := ws.index[ws.weakKeyFor(e.key)]; ok {
			if we := &ws.entries[idx]; we.alive && !we.keyRef.isZero() && !we.keyRef.alive() {
				m.reused++
			}
		}
		ws.mu.Unlock()
	}
	if err := m.wt.Set(e.key, v); err != nil {
		m.t.Fatalf("Set: %v", err)
	}
}

func (m *weakModel) remove(e *weakModelEntry) {
	e.present, e.mayVanish, e.unheldColl, e.keepValue = false, false, false, Nil
	if err := m.wt.Set(e.key, Nil); err != nil {
		m.t.Fatalf("Set nil: %v", err)
	}
}

// checkValue checks what the table holds for e.
func (m *weakModel) checkValue(e *weakModelEntry, v Value, where string) {
	m.t.Helper()
	switch {
	case v.IsNil():
		if e.present && !e.mayVanish {
			m.t.Fatalf("mode %q, %s: entry of live key %d lost", m.mode, where, e.id)
		}
	case !e.present:
		m.t.Fatalf("mode %q, %s: key %d present after removal", m.mode, where, e.id)
	case weakModelStamp(v) != e.stamp:
		m.t.Fatalf("mode %q, %s: key %d has value %d, want %d", m.mode, where, e.id, weakModelStamp(v), e.stamp)
	}
}

// drop forgets the model's reference to the key at held[i].
func (m *weakModel) drop(i int) {
	e := m.held[i]
	m.held[i] = m.held[len(m.held)-1]
	m.held[len(m.held)-1] = nil
	m.held = m.held[:len(m.held)-1]
	e.key = Nil
	if e.present {
		m.dropped[e.id] = e
	}
}

// traverse walks the table with Next. With mutate set it also overwrites and
// clears existing fields and forces collections on the way, all of which a
// traversal permits.
func (m *weakModel) traverse(mutate bool) {
	seen := make(map[int64]bool)
	heldByID := make(map[int64]*weakModelEntry, len(m.held))
	for _, e := range m.held {
		heldByID[e.id] = e
	}
	k, v, err := m.wt.Next(Nil)
	for ; err == nil && !k.IsNil(); k, v, err = m.wt.Next(k) {
		id := weakModelKeyID(m.t, k)
		if seen[id] {
			m.t.Fatalf("mode %q: key %d visited twice", m.mode, id)
		}
		seen[id] = true
		e := heldByID[id]
		if e == nil {
			e = m.dropped[id]
		}
		if e == nil {
			m.t.Fatalf("mode %q: traversal returned unknown key %d", m.mode, id)
		}
		m.checkValue(e, v, "next")
		if !mutate {
			continue
		}
		if m.rng.Intn(4) == 0 && !e.key.IsNil() {
			if m.rng.Intn(2) == 0 {
				m.remove(e) // the current field
			} else {
				m.store(e)
			}
		}
		if m.rng.Intn(4) == 0 && len(m.held) > 0 {
			o := m.held[m.rng.Intn(len(m.held))]
			// Storing to a field that may have been collected would add a
			// new one, which a traversal does not permit.
			if o.present && !o.mayVanish && m.rng.Intn(2) == 0 {
				m.store(o)
			} else {
				m.remove(o)
			}
		}
		if m.rng.Intn(64) == 0 {
			runtime.GC()
		}
	}
	if err != nil {
		m.t.Fatalf("mode %q: next: %v", m.mode, err)
	}
	for _, e := range m.held {
		if e.present && !e.mayVanish && !seen[e.id] {
			m.t.Fatalf("mode %q: traversal missed live key %d", m.mode, e.id)
		}
	}
}

func (m *weakModel) setMode(mode string) {
	m.mode = mode
	mt := NewEmptyTable()
	mt.SetString("__mode", NewString(mode))
	m.wt.SetMetatable(mt)
	for _, e := range m.held {
		// A value collected under an earlier mode stays gone.
		e.mayVanish = e.mayVanish || e.unheldColl && m.weakValues()
	}
}

// audit checks the store's internal bookkeeping.
func (m *weakModel) audit() {
	ws := m.wt.weakBackend()
	if ws == nil {
		return
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	dead := 0
	onFree := make(map[int]bool)
	for _, i := range ws.free {
		if onFree[i] {
			m.t.Fatalf("slot %d is on the free stack twice", i)
		}
		onFree[i] = true
	}
	for i := range ws.entries {
		e := &ws.entries[i]
		if got, ok := ws.index[e.indexKey]; !ok || got != i {
			m.t.Fatalf("slot %d is indexed as %d (%v)", i, got, ok)
		}
		if e.inFree != onFree[i] {
			m.t.Fatalf("slot %d: inFree = %v, on stack = %v", i, e.inFree, onFree[i])
		}
		if !e.alive {
			dead++
			if !onFree[i] {
				m.t.Fatalf("dead slot %d is not on the free stack", i)
			}
		}
	}
	if dead != ws.dead || len(ws.index) != len(ws.entries) {
		m.t.Fatalf("dead = %d, want %d; %d index keys for %d slots", ws.dead, dead, len(ws.index), len(ws.entries))
	}
}

func (m *weakModel) step() {
	switch r := m.rng.Intn(1000); {
	case r < 450:
		if len(m.held) < 300 {
			e := m.newKey()
			m.held = append(m.held, e)
			m.store(e)
		} else {
			for i := 0; i < 200; i++ {
				m.drop(m.rng.Intn(len(m.held)))
			}
		}
	case r < 600 && len(m.held) > 0:
		m.store(m.held[m.rng.Intn(len(m.held))])
	case r < 700 && len(m.held) > 0:
		m.remove(m.held[m.rng.Intn(len(m.held))])
	case r < 800 && len(m.held) > 0:
		m.drop(m.rng.Intn(len(m.held)))
	case r < 960 && len(m.held) > 0:
		e := m.held[m.rng.Intn(len(m.held))]
		m.checkValue(e, m.wt.Get(e.key), "get")
	case r < 970:
		m.traverse(false)
	case r < 980:
		m.traverse(true)
	case r < 995:
		runtime.GC()
	case r < 998:
		sweepAllWeakTables()
	default:
		m.setMode([]string{"k", "v", "kv", ""}[m.rng.Intn(4)])
	}
}

// TestWeakTableProperty runs random inserts, overwrites, deletes, lookups,
// traversals, sweeps and mode changes under forced collections, with keys
// dropped so that later ones are allocated at their addresses.
func TestWeakTableProperty(t *testing.T) {
	steps := 6000
	if testing.Short() {
		steps = 2000
	}
	for _, mode := range []string{"k", "v", "kv"} {
		t.Run(mode, func(t *testing.T) {
			reused := 0
			for seed := int64(1); seed <= 4; seed++ {
				m := &weakModel{
					t:       t,
					rng:     rand.New(rand.NewSource(seed)),
					wt:      NewEmptyTable(),
					dropped: make(map[int64]*weakModelEntry),
				}
				m.setMode(mode)
				for i := 0; i < steps; i++ {
					m.step()
					if i%256 == 0 {
						m.audit()
					}
				}
				for _, e := range m.held {
					m.checkValue(e, m.wt.Get(e.key), "final get")
				}
				m.traverse(false)
				m.audit()
				reused += m.reused
			}
			t.Logf("%d stores met the entry of a collected key", reused)
			if mode != "v" && reused == 0 {
				t.Error("no key was allocated at the address of a collected key; the test did not exercise address reuse")
			}
		})
	}
}
