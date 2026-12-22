package vm

import (
	"fmt"
	"math"
	"math/bits"
	"strings"
	"sync/atomic"
	"unsafe"
)

// Table represents a Lua table (§2.1). It has both an array part (for
// sequential integer keys 1..n) and a hash part (for all other keys).
// The keys slice maintains insertion order so that next() is deterministic.
//
// Create tables with NewEmptyTable or NewTableWithSize, not with a Table
// literal or variable. Go places a package-level `var t = &vm.Table{}` in
// static data instead of on the heap, and with Go 1.24 the process aborts, with
// an error that cannot be recovered, when a script uses such a table as a key
// or value of a weak table or makes it weak.
//
// Nil-value invariant: Get, GetInt, and GetString always return a valid Value.
// They never return raw Go nil. Missing keys and deleted keys both return the
// canonical Nil value (Value{typ: typeNil}). Since Value is a struct (not a
// pointer), it is impossible for a raw Go nil to escape through these methods.
//
// The array part may contain interior holes (nil-valued slots) after
// deletion of non-trailing keys. shrinkArray removes only trailing nils.
// Next() skips nil-valued array entries so that pairs() iteration never
// exposes holes to Lua code.
//
// The hash part uses tombstone-on-nil: setting a hash key to nil removes
// the entry from the map but leaves the key in the ordered keys slice as
// a dead key. This allows ongoing pairs() iteration to skip over deleted
// entries without losing position. Dead keys are revived on re-insertion.
//
// Ordered-keys invariants, which every mutation path must preserve:
//
//	(1) t.keys holds no key twice — a duplicate live key makes nextHashAfter
//	    return that key as its own successor, so pairs() never terminates.
//	(2) t.deadKeys is exactly the number of entries in t.keys with no live
//	    storage entry. It guards the tombstone-revival scans, so an undercount
//	    lets a re-inserted key be appended a second time, breaking (1). The
//	    slots of keys that moved to the array part are not among them; those
//	    are listed in the movedSlots until they are dropped.
//	(3) an entry for an integer key in 1..len(t.array) is never live: a key
//	    lives in the array part or in the hash part, not in both. next()
//	    therefore goes from the array part to the start of the hash part
//	    without having to know how the traversal got there. When the array
//	    part shrinks, the tombstones of its indices lose their keys (see
//	    releaseArrayIndices), so that next() still takes such an index for
//	    a former array index. A tombstone without a key holds Nil; (1) does
//	    not apply to it.
//
// Assigning to a field that exists must not move its key, neither from one part
// to the other nor within t.keys, since Lua allows it during a traversal. Only
// storing a new key may reorganize the table.
//
// Concretely: bump deadKeys on every live->dead transition, drop it on every
// dead->live revival and whenever a dead key leaves t.keys, and never probe
// liveness (getKeyValue) after the storage entry it probes has been removed.
// checkInvariants audits these properties in tests.
//
// Two optimizations now rest on those invariants and would fail silently if
// they were weakened, so weaken them nowhere:
//
//   - nextHashAfter caches the slot of the last key next() returned and reuses
//     it whenever that slot still holds the key being asked about. That is only
//     the right answer because (1) guarantees no *other* slot holds an equal
//     key whose successor would differ.
//   - the deadIndex (see below) identifies tombstones by their normalized key
//     rather than by slot, so two slots holding the same key would make a
//     revival free the wrong one. It is built and discarded on the strength of
//     (2), which tells it how many tombstones to expect.
//
// String keys are stored in a separate strHash map, and integer keys in a
// separate intHash map, to avoid the overhead of boxing Go strings/int64s
// into the any interface required by the general hash map.
type Table struct {
	array     []Value          // sequential integer-keyed part (indices 1..n)
	hash      map[any]Value    // associative part for non-string, non-integer, non-sequential keys
	strHash   map[string]Value // associative part for string keys (avoids any boxing)
	sstr      smallStrStore    // inline string-key store; nil = unused or migrated to strHash
	intHash   map[int64]Value  // associative part for integer keys outside array range (avoids any boxing)
	keys      []Value          // insertion-ordered hash keys (may contain dead keys)
	deadKeys  int              // count of keys in t.keys not in t.hash/strHash/intHash/sstr
	iterBound int              // upper bound on keys slice for next() iteration (0 = no limit)
	iterIdx   int32            // t.keys index of the entry next() returned last (probe hint)
	noPromote int32            // intHash size at which array promotion was last declined
	lowTomb   int32            // no dead slot in t.keys has a positive integer key below this; 0 = none has one
	isThread  bool             // true if this table represents a coroutine thread
	keyShifts uint32           // counts the times that entries of t.keys changed their slots (see ForEach)
	walkers   int32            // ForEach calls that are reading t.keys; accessed atomically
	keysGrown bool             // t.keys has outgrown its first allocation, so its capacity is no hint (see mapHint)
	metatable LuaTable         // per-table metatable for operator/event overrides
	extra     *tableExtra      // lazily allocated; holds rarely-used thread/weak state
}

// tableExtra holds Table fields that only a tiny minority of tables ever use:
// the coroutine-VM back-reference (thread tables) and weak-table storage (tables
// with __mode set). Keeping them off the main Table struct shrinks the
// common-case footprint and, more importantly, removes two pointer words from
// the GC scan of every ordinary table. It is allocated lazily — `extra` stays
// nil for the overwhelming majority of tables. The hot table fields (isThread,
// metatable, the storage maps, the iteration cursor) remain inline.
type tableExtra struct {
	vmRef    *VM           // reference to coroutine VM (only set for thread tables)
	weakMode weakTableMode // controls whether table has weak keys, values, or both
	weak     *weakStore    // non-nil when weakMode != 0; replaces normal storage
	dead     *deadIndex    // tombstone index; nil until a big table needs one
	moved    *movedSlots   // t.keys slots of keys that moved to the array part; nil = none
}

// deadIndex is the O(1) tombstone lookup for a table whose ordered keys slice
// has grown past deadIndexThreshold. Without it, every insert into a table
// that holds tombstones costs a linear pass over t.keys — once to look for the
// inserted key's own tombstone (revival) and once more, in reuseOrAppendKey,
// to find a dead slot to overwrite — so a delete-everything/refill cycle is
// quadratic in the number of keys.
//
// The index holds the same normalized key forms the storage maps use
// (hashKey), split by type exactly like the storage maps themselves: string
// and integer tombstones stay unboxed, so marking and probing them costs no
// allocation. It is built lazily by buildDeadIndex on the first insert that
// needs it and dropped again as soon as deadKeys returns to zero, so its
// memory is proportional to the tombstones actually outstanding.
//
// scan is a monotone lower bound on the first dead slot: every t.keys index
// below it is known live. reuseOrAppendKey resumes there instead of at 0,
// which makes a bulk refill linear overall. Anything that can put a tombstone
// below the bound — a fresh delete, or a splice that shifts slot indices —
// must reset it to 0.
type deadIndex struct {
	str   map[string]struct{} // tombstoned string keys
	ints  map[int64]struct{}  // tombstoned integer keys
	other map[any]struct{}    // tombstoned bool/float/pointer keys, in hashKey form
	scan  int                 // t.keys indices below this hold no tombstone
}

// movedSlots lists the keys that moved from the hash part to the array part and
// whose slots are still in t.keys.
//
// Cutting each slot out of a long key list as its key moves would make a table
// filled back to front, or by swapped pairs, quadratic. So the slots stay behind
// until dropMovedSlots removes them all in one pass. Meanwhile they are dead,
// but not tombstones: no new key takes one, so that the insertion order is what
// it would be had they been removed at once. All of the keys are indices of the
// array part; when that shrinks, the slots go first (see dropIndexTombstones).
type movedSlots struct {
	keys map[int64]struct{}
	iter int // how many of them there were when the traversal of iterBound started
	lead int // t.keys indices below this hold only such slots
	work int // t.keys entries that searches for a tombstone have gone through
}

// shortKeys is the t.keys length up to which the slot of a moved key is removed
// right away. A variable only so that tests can force either way; never written
// outside tests.
var shortKeys = 32

// deadIndexThreshold is the t.keys length below which tombstone handling stays
// index-free: on a short keys slice the original linear scan is cheaper than
// allocating (and then freeing) the index, and it keeps small tables — the
// overwhelming majority — allocating exactly as they did before. A variable
// only so that tests can force either path and check the two agree on the
// (observable) slot each insert takes; never written outside tests.
var deadIndexThreshold = 32

func (d *deadIndex) addStr(s string) {
	if d.str == nil {
		d.str = make(map[string]struct{})
	}
	d.str[s] = struct{}{}
}

func (d *deadIndex) addInt(k int64) {
	if d.ints == nil {
		d.ints = make(map[int64]struct{})
	}
	d.ints[k] = struct{}{}
}

func (d *deadIndex) addOther(hk any) {
	if d.other == nil {
		d.other = make(map[any]struct{})
	}
	d.other[hk] = struct{}{}
}

// add records the tombstone for an ordered-keys entry.
func (d *deadIndex) add(k Value) {
	switch k.typ {
	case typeNil: // a tombstone without a key needs no record, see has
	case typeString:
		d.addStr(k.asString())
	case typeInt:
		d.addInt(k.ival())
	default:
		d.addOther(hashKey(k))
	}
}

// has reports whether the ordered-keys entry k is a tombstone.
func (d *deadIndex) has(k Value) bool {
	switch k.typ {
	case typeNil:
		return true
	case typeString:
		_, ok := d.str[k.asString()]
		return ok
	case typeInt:
		_, ok := d.ints[k.ival()]
		return ok
	default:
		if d.other == nil {
			return false
		}
		_, ok := d.other[hashKey(k)]
		return ok
	}
}

// remove drops the tombstone record for an ordered-keys entry.
func (d *deadIndex) remove(k Value) {
	switch k.typ {
	case typeNil:
	case typeString:
		delete(d.str, k.asString())
	case typeInt:
		delete(d.ints, k.ival())
	default:
		if d.other != nil {
			delete(d.other, hashKey(k))
		}
	}
}

// deadTracking returns the table's tombstone index if one has been built, or
// nil. While it is nil a delete costs only the deadKeys counter, so tables
// that never revive or reuse a tombstone never pay for the index.
func (t *Table) deadTracking() *deadIndex {
	if e := t.extra; e != nil {
		return e.dead
	}
	return nil
}

// markDeadStr/markDeadInt/markDeadOther record a live->dead transition in the
// tombstone index, if one exists. They must be called at every site that
// increments deadKeys, using the same normalized key form the storage map uses.
func (t *Table) markDeadStr(s string) {
	if d := t.deadTracking(); d != nil {
		d.addStr(s)
		d.scan = 0
	}
}

func (t *Table) markDeadInt(k int64) {
	if d := t.deadTracking(); d != nil {
		d.addInt(k)
		d.scan = 0
	}
}

func (t *Table) markDeadOther(hk any) {
	if d := t.deadTracking(); d != nil {
		d.addOther(hk)
		d.scan = 0
	}
}

// movedSlots returns the slots in t.keys that moved keys left behind, or nil if
// there are none.
func (t *Table) movedSlots() *movedSlots {
	if e := t.extra; e != nil {
		return e.moved
	}
	return nil
}

// has reports whether the ordered-keys entry k is the slot of a moved key.
func (m *movedSlots) has(k Value) bool {
	if m == nil || k.typ != typeInt {
		return false
	}
	_, ok := m.keys[k.ival()]
	return ok
}

// buildDeadIndex scans t.keys once and records every tombstone it holds. The
// scan stops as soon as all deadKeys tombstones have been found. Its cost is
// amortized over the revivals and slot reuses of the current tombstone epoch,
// which ends (and frees the index) when deadKeys returns to zero.
//
// pending is the key whose storage entry the caller has *already* inserted (the
// ordered keys slice is updated after the storage): its slot would probe as
// live, so it is recognized by its value instead. Callers must only call this
// while deadKeys > 0, on behalf of a new key.
func (t *Table) buildDeadIndex(pending Value) *deadIndex {
	d := &deadIndex{}
	m := t.movedSlots()
	found, i := 0, 0
	for ; i < len(t.keys); i++ {
		k := t.keys[i]
		if k.RawEqual(pending) {
			d.add(k)
		} else if _, alive := t.getKeyValue(k); !alive && !m.has(k) {
			d.add(k)
		} else {
			continue
		}
		if found++; found == t.deadKeys {
			break
		}
	}
	t.ensureExtra().dead = d
	t.chargeMovedSlots(i)
	return d
}

// chargeMovedSlots accounts for a search through n entries of t.keys on behalf
// of a new key. Slots of moved keys may have been in its way, so they are
// dropped once such searches have cost as much as dropping them does.
func (t *Table) chargeMovedSlots(n int) {
	if m := t.movedSlots(); m != nil {
		if m.work += n; m.work >= len(t.keys) {
			t.dropMovedSlots()
		}
	}
}

// clearDeadTracking frees the tombstone index. Called when no tombstones
// remain, and when the table's normal storage is torn down entirely.
func (t *Table) clearDeadTracking() {
	if e := t.extra; e != nil {
		e.dead = nil
	}
}

// reviveDeadStr/reviveDeadInt/reviveDeadOther revive the tombstone for a key
// being (re-)inserted, if t.keys already holds a slot for it. The slot itself
// is left untouched, so the key keeps its original iteration position.
// Returning true means the caller must not add the key to t.keys again.
//
// The caller must have established that the key is not currently live in the
// storage maps, or was not live before the insert it just performed, so a
// t.keys entry with an equal normalized key is necessarily that key's
// tombstone.
func (t *Table) reviveDeadStr(s string) bool {
	d := t.deadTracking()
	if d == nil {
		if n := len(t.keys); n <= deadIndexThreshold {
			for _, hk := range t.keys {
				if hk.typ == typeString && hk.asString() == s {
					t.deadKeys--
					return true
				}
			}
			return false
		}
		// Probe the first few slots directly, exactly as the old unbounded
		// scan did, before paying to build the index: a short-lived
		// delete/re-insert of a key near the front stays index-free.
		for i := 0; i < deadIndexThreshold; i++ {
			if hk := t.keys[i]; hk.typ == typeString && hk.asString() == s {
				t.deadKeys--
				return true
			}
		}
		d = t.buildDeadIndex(NewString(s))
	}
	if _, dead := d.str[s]; !dead {
		return false
	}
	delete(d.str, s)
	t.dropDeadKey()
	return true
}

func (t *Table) reviveDeadInt(k int64) bool {
	d := t.deadTracking()
	if d == nil {
		bound := len(t.keys)
		if bound > deadIndexThreshold {
			bound = deadIndexThreshold
		}
		for i := 0; i < bound; i++ {
			if hk := t.keys[i]; hk.typ == typeInt && hk.ival() == k {
				t.deadKeys--
				return true
			}
		}
		if len(t.keys) <= deadIndexThreshold {
			return false
		}
		d = t.buildDeadIndex(Value{typ: typeInt, n: uint64(k)})
	}
	if _, dead := d.ints[k]; !dead {
		return false
	}
	delete(d.ints, k)
	t.dropDeadKey()
	return true
}

func (t *Table) reviveDeadOther(keyValue Value, hk any) bool {
	d := t.deadTracking()
	if d == nil {
		bound := len(t.keys)
		if bound > deadIndexThreshold {
			bound = deadIndexThreshold
		}
		for i := 0; i < bound; i++ {
			if t.keys[i].RawEqual(keyValue) {
				t.deadKeys--
				return true
			}
		}
		if len(t.keys) <= deadIndexThreshold {
			return false
		}
		d = t.buildDeadIndex(keyValue)
	}
	if d.other == nil {
		return false
	}
	if _, dead := d.other[hk]; !dead {
		return false
	}
	delete(d.other, hk)
	t.dropDeadKey()
	return true
}

// dropDeadKey accounts for one tombstone leaving the table, freeing the index
// once the last one is gone.
func (t *Table) dropDeadKey() {
	t.deadKeys--
	if t.deadKeys == 0 {
		t.clearDeadTracking()
	}
}

// ensureExtra returns the table's extra block, allocating it on first use.
func (t *Table) ensureExtra() *tableExtra {
	if t.extra == nil {
		t.extra = &tableExtra{}
	}
	return t.extra
}

// weakBackend returns the table's weak storage, or nil if the table is not a
// weak table. Cheap on the common path (one pointer load, like the old
// `t.weak != nil` check).
func (t *Table) weakBackend() *weakStore {
	if t.extra != nil {
		return t.extra.weak
	}
	return nil
}

// weakModeOf returns the table's weak mode (weakNone for ordinary tables).
func (t *Table) weakModeOf() weakTableMode {
	if t.extra != nil {
		return t.extra.weakMode
	}
	return weakNone
}

// skInline is the capacity of a table's inline string-key store. A table with
// up to skInline string keys holds them in a smallStrStore (linear-scanned, no
// hashing); the (skInline+1)-th distinct string key migrates the whole set to
// the strHash map. A Go map past 8 entries costs over a kilobyte before its
// first value, several times the inline store, so 12 keeps record-shaped tables
// clear of it; much beyond that a lookup that misses costs more than hashing.
const skInline = 12

// skSmall is the step an un-hinted store grows to before skInline, so that a
// record of 3 to 8 fields built by assignment does not pay for skInline slots.
const skSmall = 8

// strEntry is one slot of a table's inline string-key store.
type strEntry struct {
	name string
	val  Value
}

// smallStrStore is a table's inline store for its first few string keys. It is
// a value-lookup accelerator only: the table's ordered keys slice (t.keys)
// still records every string key for deterministic next()/pairs iteration,
// exactly as it does for map-backed keys. Entries here are unordered (iteration
// order comes from t.keys), so deletion is an O(1) swap-remove.
//
// The store is a slice so that the very common 1-2-string-key table (e.g.
// {left=,right=} tree nodes) pays for two slots, not skInline of them. It
// starts at capacity 2 (or the NEWTABLE nhash hint, visible as cap(t.keys))
// and grows to skSmall, then skInline — two reallocs at most, never an append
// cascade.
// A nil store means "no inline store" (no string keys yet, or already
// migrated to strHash); a non-nil store — even one emptied by deletions —
// means the table is in inline mode. setStrHash relies on that distinction,
// so shrinking must never replace a non-nil store with nil.
type smallStrStore []strEntry

// find returns the index of name in the store, or -1 if absent.
//
// The last byte is compared before the strings are: field names of one length
// are common in a record, and telling them apart inline saves the call into the
// runtime that a full comparison costs. The last byte rather than the first,
// because names in one table are likelier to share a prefix.
func (s smallStrStore) find(name string) int {
	if len(name) == 0 {
		return s.findEmpty()
	}
	last := name[len(name)-1]
	for i := range s {
		if e := s[i].name; len(e) == len(name) && e[len(e)-1] == last && e == name {
			return i
		}
	}
	return -1
}

// findEmpty is find for the empty string, which has no last byte to compare.
func (s smallStrStore) findEmpty() int {
	for i := range s {
		if s[i].name == "" {
			return i
		}
	}
	return -1
}

// SetThread marks this table as a coroutine thread.
func (t *Table) SetThread(v bool) { t.isThread = v }

// IsThread returns whether this table represents a coroutine thread.
func (t *Table) IsThread() bool { return t.isThread }

// SetVMRef stores a reference to the coroutine VM on this thread table.
func (t *Table) SetVMRef(vm *VM) { t.ensureExtra().vmRef = vm }

// VMRef returns the coroutine VM reference, or nil if not set.
func (t *Table) VMRef() *VM {
	if t.extra != nil {
		return t.extra.vmRef
	}
	return nil
}

// maxTableEntries caps the array part of a table to bound runaway growth
// (e.g. an unbounded `t[#t+1] = v` loop inside pcall). Without this cap the
// underlying Go runtime.growslice eventually reaches its host-allocation
// limit and calls runtime.throw("out of memory"), which is uncatchable
// (recover() does not catch runtime.throw) and aborts the embedding
// process. The cap of 1<<22 (~4.2M entries) consumes ~167MB at 40B/Value
// before the cap fires; the last growslice expansion needs ~200MB of
// transient old+new headroom, well below any sane host memory budget so
// the Go allocator never reaches its throw path. The cap is far above
// any realistic Lua table workload (stress tests use 10K-class sizes).
// Once exceeded, Set/SetInt raise a Lua "not enough memory" error that
// pcall absorbs (matching reference Lua 5.5 behavior).
const maxTableEntries = 1 << 22

// NewEmptyTable creates a new empty table.
func NewEmptyTable() *Table {
	return &Table{}
}

// tableBlockSlots is the largest hash hint served by the co-allocated
// small-table block below.
const tableBlockSlots = 2

// tableBlock2 co-allocates a Table with two-slot inline backing arrays for its
// ordered keys slice and its inline string store. A hinted constructor like
// {left = l, right = r} otherwise costs three heap objects of identical
// lifetime — the Table, the keys backing and the smallStrStore backing — so
// folding them into one block cuts the allocation count of record-shaped
// tables by three.
//
// The inline arrays are owned exclusively by this table's slices, and they
// live exactly as long as the Table does. That is the whole subtlety: when a
// slice outgrows its inline backing (append realloc, sstr growth, migration to
// a map, weak-mode switch) the abandoned entries are NOT garbage — they are
// still reachable from the Table — so every abandonment site must zero them,
// or the table pins values and strings it no longer holds.
type tableBlock2 struct {
	t    Table
	keys [tableBlockSlots]Value
	sstr [tableBlockSlots]strEntry
}

// tableBlock1 is the nhash == 1 size class ({value = v}, {n = ...},
// {__index = ...}): one inline keys slot, plus the two string-store slots the
// first-string-key path would allocate anyway.
type tableBlock1 struct {
	t    Table
	keys [1]Value
	sstr [tableBlockSlots]strEntry
}

// Table must stay the first field of both blocks: &block.t is then the base
// address of the allocation, which runtime.SetFinalizer (gc.go) requires.
var (
	_ [unsafe.Offsetof(tableBlock1{}.t)]struct{} = [0]struct{}{}
	_ [unsafe.Offsetof(tableBlock2{}.t)]struct{} = [0]struct{}{}
)

// NewTableWithSize creates a table with preallocated array and keys space.
// The hash maps themselves are lazily allocated on first use since we cannot
// predict whether keys will be strings, integers, or other types.
func NewTableWithSize(narray, nhash int) *Table {
	// Small hash hint: co-allocate the Table with its keys and string-store
	// backing in one block. The three-index slice expressions cap each slice
	// at its own inline array so an append can never spill into the
	// neighbouring field — it reallocates instead, and the abandonment sites
	// zero what it leaves behind. A non-nil but empty sstr simply puts the
	// table in inline string-key mode from birth, which every sstr site
	// already treats as "no string keys yet".
	switch {
	case nhash == 1:
		b := &tableBlock1{}
		b.t.keys = b.keys[:0:1]
		b.t.sstr = b.sstr[:0:tableBlockSlots]
		if narray > 0 {
			b.t.array = make([]Value, 0, narray)
		}
		return &b.t
	case nhash > 0 && nhash <= tableBlockSlots:
		b := &tableBlock2{}
		b.t.keys = b.keys[:0:tableBlockSlots]
		b.t.sstr = b.sstr[:0:tableBlockSlots]
		if narray > 0 {
			b.t.array = make([]Value, 0, narray)
		}
		return &b.t
	}
	t := &Table{}
	if narray > 0 {
		t.array = make([]Value, 0, narray)
	}
	if nhash > 0 {
		t.keys = make([]Value, 0, nhash)
	}
	return t
}

// maxTablePrealloc caps how many slots EnsureHashSize reserves. Go's make
// zero-fills the whole backing array, so an unbounded hint would be an unbounded
// allocation; a table that really fills past this point grows on demand.
const maxTablePrealloc = 1 << 16

// EnsureHashSize makes room for n keys in the hash part, so that a table about
// to be filled does not grow step by step. Like the hints of NewTableWithSize,
// n is advisory.
func (t *Table) EnsureHashSize(n int) {
	n = min(n, maxTablePrealloc)
	if t.weakBackend() != nil || cap(t.keys) >= n {
		return
	}
	old := t.keys
	t.keys = make([]Value, len(old), n)
	copy(t.keys, old)
	t.keysGrown = false // the capacity is a hint again, see mapHint
	if c := cap(old); c <= skInline && !t.isWalked() {
		clear(old[:c]) // see appendKey
	}
}

// EnsureArraySize grows the array part to at least n slots, filling new
// slots with Nil. This allows subsequent SetInt calls to place values
// directly into the array part even if some intermediate indices are nil.
func (t *Table) EnsureArraySize(n int) {
	if t.weakBackend() != nil {
		return // weak tables don't use array part
	}
	if n > len(t.array) {
		if n > cap(t.array) {
			newArray := make([]Value, n)
			copy(newArray, t.array)
			t.array = newArray
		} else {
			t.array = t.array[:n]
		}
		t.absorbHashIndices(n)
	}
}

// absorbHashIndices moves hash-resident integer keys in 1..n into the array
// part after the array has grown to cover them. Lookups read the array first,
// so an entry left in the hash for a now-covered index would read as nil while
// pairs() still visited it — the same key reachable through two storages. The
// in-tree callers pass fresh tables (table.pack, the vararg table), so this
// costs one nil-map check there; only an embedder growing a populated table
// pays for the walk.
func (t *Table) absorbHashIndices(n int) {
	for k, v := range t.intHash {
		if k >= 1 && k <= int64(n) && !v.IsNil() {
			t.array[k-1] = v
			delete(t.intHash, k)
			t.moveKeyOut(k)
		}
	}
	for k, v := range t.hash {
		if ik, ok := k.(int64); ok && ik >= 1 && ik <= int64(n) && !v.IsNil() {
			t.array[ik-1] = v
			delete(t.hash, k)
			t.moveKeyOut(ik)
		}
	}
	t.compactMovedSlots()
}

// mapHint returns the size hint for a hash map about to receive resident
// existing entries. A constructor's hint is visible as the capacity of t.keys
// (NEWTABLE preallocates it), so the slots still free there are entries the
// constructor is going to add. That reading only holds while the table is
// young: once t.keys has grown on its own (keysGrown) or holds more than a
// record's worth of keys, its capacity says nothing about how many keys of one
// more storage class will follow, and trusting it would give a table of
// thousands of string keys a map of thousands of slots for its first integer
// key. The length alone cannot tell, because t.keys empties again, capacity
// kept, when its integer keys move to the array part.
func (t *Table) mapHint(resident int) int {
	if t.keysGrown || len(t.keys) > skInline {
		return resident
	}
	return resident + cap(t.keys) - len(t.keys)
}

// ensureStrHash lazily initializes the string hash map.
func (t *Table) ensureStrHash() map[string]Value {
	if t.strHash == nil {
		// The map takes over a full inline store plus the key that did not fit.
		t.strHash = make(map[string]Value, max(t.mapHint(len(t.sstr)), skInline+1))
	}
	return t.strHash
}

// ensureHash lazily initializes the general hash map.
func (t *Table) ensureHash() map[any]Value {
	if t.hash == nil {
		t.hash = make(map[any]Value, t.mapHint(0))
	}
	return t.hash
}

// ensureIntHash lazily initializes the integer hash map.
func (t *Table) ensureIntHash() map[int64]Value {
	if t.intHash == nil {
		t.intHash = make(map[int64]Value, t.mapHint(0))
	}
	return t.intHash
}

// updateIntHash stores value under integer key k if the hash part holds that
// key, and reports whether it did. An assignment to the index just past the
// array part has to try this first: moving an existing key into the array part
// would make a traversal parked on it, or yet to reach it, lose its place.
// Like in reference Lua, the key stays in the hash part until a new key makes
// the table reorganize.
func (t *Table) updateIntHash(k int64, value Value) bool {
	if t.intHash == nil {
		return false
	}
	if _, ok := t.intHash[k]; !ok {
		return false
	}
	t.intHash[k] = value
	return true
}

// setIntHash inserts, updates, or deletes an integer hash entry while keeping
// the ordered keys slice in sync.
func (t *Table) setIntHash(k int64, value Value) {
	// Key novelty is read off the map's length around one operation, as in
	// setStrHash, rather than probed for separately.
	if value.IsNil() {
		if t.intHash != nil {
			oldLen := len(t.intHash)
			delete(t.intHash, k)
			if len(t.intHash) != oldLen {
				t.deadKeys++
				t.markDeadInt(k)
				if k >= 1 && k <= math.MaxInt32 && (t.lowTomb == 0 || k < int64(t.lowTomb)) {
					t.lowTomb = int32(k)
				}
			}
		}
		return
	}
	ih := t.ensureIntHash()
	oldLen := len(ih)
	ih[k] = value
	if len(ih) != oldLen {
		if !(t.deadKeys > 0 && t.reviveDeadInt(k)) {
			t.reuseOrAppendKey(Value{typ: typeInt, n: uint64(k)})
		}
		t.maybePromoteIntKeys()
	}
}

// promoteMinHash is the integer-hash population below which array promotion is
// never considered. Reference Lua rehashes on every hash-part overflow; golua
// only checks at power-of-two populations (see maybePromoteIntKeys), and below
// this size the map is cheap enough that the scan would not pay for itself.
const promoteMinHash = 8

// maybePromoteIntKeys is golua's analogue of reference Lua's
// rehash()/computesizes() (ltable.c). golua's array part otherwise engages
// only on an exact append (i == len+1), so a table filled from 2, backwards,
// or by stride keeps every key in map[int64]Value *and* a boxed mirror of it
// in t.keys forever — several times the memory of an array, with map probes
// on every access. When the integer hash reaches a power-of-two population,
// count the positive integer keys in power-of-two bins and, if some array size
// n would be more than half occupied, grow the array part to n (holes allowed)
// and move keys 1..n out of the hash.
//
// Cost: the scan is O(len(intHash)) but only runs at doubling points, so the
// amortized cost per insert is O(1). A table that oscillates across a doubling
// boundary would rescan on every crossing, so a declined scan records the
// population in noPromote and is not repeated until the hash grows past it.
func (t *Table) maybePromoteIntKeys() {
	n := len(t.intHash)
	if n < promoteMinHash || n&(n-1) != 0 || int32(n) <= t.noPromote {
		return
	}
	// nums[b] counts candidate keys k with 2^(b-1) < k <= 2^b, as in Lua's
	// countint/luaO_ceillog2 binning.
	var nums [64]int
	total := 0
	for k := range t.intHash {
		if k >= 1 && k <= maxTableEntries {
			nums[bits.Len64(uint64(k-1))]++
			total++
		}
	}
	// Entries already in the array part count toward occupancy too.
	for i := range t.array {
		if !t.array[i].IsNil() {
			nums[bits.Len64(uint64(i))]++
			total++
		}
	}
	// computesizes: the largest power-of-two size that would be more than
	// half occupied. Sizes past maxTableEntries are never considered, so the
	// len(t.array) <= maxTableEntries invariant the append paths rely on to
	// stay clear of Go's fatal OOM still holds.
	size, sum, twoToB := 0, 0, 1
	for b := 0; b < len(nums) && twoToB/2 < total && twoToB <= maxTableEntries; b++ {
		sum += nums[b]
		if sum > twoToB/2 {
			size = twoToB
		}
		twoToB *= 2
	}
	if size <= len(t.array) {
		t.noPromote = int32(n)
		return
	}
	t.promoteIntKeysTo(size)
}

// promoteIntKeysTo grows the array part to size (holes allowed) and moves
// every integer key in 1..size out of the hash part, rewriting t.keys in a
// single pass: every live hash key is recorded there, so the same pass both
// migrates the values and drops the promoted keys' slots.
func (t *Table) promoteIntKeysTo(size int) {
	newArr := make([]Value, size)
	copy(newArr, t.array)
	t.array = newArr

	d := t.deadTracking()
	m := t.movedSlots()
	keys := t.beginCompaction()
	for _, kv := range t.keys {
		if kv.typ == typeInt {
			if k := kv.ival(); k >= 1 && k <= int64(size) {
				if m.has(kv) {
					continue // it moved earlier
				}
				if v, ok := t.intHash[k]; ok {
					t.array[k-1] = v
					delete(t.intHash, k)
				} else if t.hash != nil {
					// Defensive: a float-keyed insert that normalized to an
					// integer can live in the general hash (rehashToArray
					// handles the same case).
					if v, ok := t.hash[k]; ok {
						t.array[k-1] = v
						delete(t.hash, k)
					} else {
						t.dropPromotedTombstone(d, k)
					}
				} else {
					t.dropPromotedTombstone(d, k)
				}
				continue // the key now lives in the array part
			}
		}
		keys = append(keys, kv)
	}
	t.endCompaction(keys)
	t.noPromote = 0
	// Absorb whatever now sits directly above the enlarged array. Without
	// this, a backward fill (t[20]..t[1]) that promotes at 16 would strand
	// keys 17..20 in the hash part forever — the exact-append path that
	// normally drains them never fires again — leaving pairs() to visit
	// 1..16 in array order and then 20,19,18,17. Reference Lua ends that
	// fill with every key in its array part, in ascending order; draining
	// here keeps golua matching it.
	t.rehashToArray()
}

// dropPromotedTombstone accounts for a dead integer key whose t.keys slot is
// being removed by promotion: the array slot stays a hole, so the key remains
// invisible, but the tombstone is gone and deadKeys must follow.
func (t *Table) dropPromotedTombstone(d *deadIndex, k int64) {
	if d != nil {
		delete(d.ints, k)
	}
	t.deadKeys--
	if t.deadKeys == 0 {
		t.clearDeadTracking()
	}
}

// hashKey converts a Value to a map key.
func hashKey(v Value) any {
	switch v.typ {
	case typeNil:
		return nil
	case typeBool:
		return v.n != 0
	case typeInt:
		return v.ival()
	case typeFloat:
		// If float is an integer, use int key for consistency
		f := v.fval()
		if i := int64(f); float64(i) == f {
			return i
		}
		return f
	case typeString:
		return v.asString()
	default:
		// Tables, functions use pointer identity
		return v.ptr
	}
}

// setHash inserts, updates, or deletes a non-string hash entry while keeping
// the ordered keys slice in sync. The keyValue is the original Value (used for
// the ordered keys slice), and hk is its normalized hash-key form (used as the
// Go map key, with float-that-is-int already normalized to int64 etc.).
func (t *Table) setHash(keyValue Value, hk any, value Value) {
	if value.IsNil() {
		if t.hash != nil {
			oldLen := len(t.hash)
			delete(t.hash, hk)
			if len(t.hash) != oldLen {
				t.deadKeys++
				t.markDeadOther(hk)
			}
		}
	} else {
		h := t.ensureHash()
		oldLen := len(h)
		h[hk] = value
		if len(h) != oldLen {
			if !(t.deadKeys > 0 && t.reviveDeadOther(keyValue, hk)) {
				t.reuseOrAppendKey(keyValue)
			}
		}
	}
}

// setStrHash inserts, updates, or deletes a string key, keeping the ordered
// keys slice in sync. String keys live in the inline smallStrStore until the
// (skInline+1)-th distinct key arrives, at which point the whole set migrates
// to the strHash map. t.keys — the ordered key list next()/pairs depend on —
// is maintained identically in both modes.
//
// On the map path, both insert and delete detect key novelty with a len()
// compare around the single map operation rather than a separate hashed probe.
//
// boxedKey, when it is a string Value, is the caller's already-boxed form of s
// (e.g. an interpreter constant or a Set key); it is threaded through to
// addStrKey so appending a new key to t.keys need not re-box s into `any`.
// Callers that only hold the Go string pass Nil.
func (t *Table) setStrHash(s string, boxedKey, value Value) {
	if value.IsNil() {
		// Delete. The key stays in t.keys as a dead tombstone so an
		// in-progress next() keeps its position; deadKeys is bumped.
		if t.sstr != nil {
			if i := t.sstr.find(s); i >= 0 {
				last := len(t.sstr) - 1
				t.sstr[i] = t.sstr[last]
				t.sstr[last] = strEntry{} // release the string and value for GC
				t.sstr = t.sstr[:last]    // stays non-nil even when emptied
				t.deadKeys++
				t.markDeadStr(s)
			}
			return
		}
		if t.strHash != nil {
			oldLen := len(t.strHash)
			delete(t.strHash, s)
			if len(t.strHash) != oldLen {
				t.deadKeys++
				t.markDeadStr(s)
			}
		}
		return
	}

	// Insert or update.
	if t.sstr != nil {
		if i := t.sstr.find(s); i >= 0 {
			t.sstr[i].val = value // update in place
			return
		}
		if n := len(t.sstr); n < skInline {
			if n == cap(t.sstr) {
				// 2 -> skSmall -> skInline, never an append cascade.
				c := skInline
				if n < skSmall {
					c = skSmall
				}
				grown := make(smallStrStore, n, c)
				copy(grown, t.sstr)
				// Zero the abandoned store: a co-allocated inline backing
				// (tableBlock1/2) lives as long as the Table itself, so the
				// stale copies would keep pinning their strings and values.
				clear(t.sstr[:cap(t.sstr)])
				t.sstr = grown
			}
			t.sstr = append(t.sstr, strEntry{name: s, val: value})
			t.addStrKey(s, boxedKey)
			return
		}
		// Inline store full and s is new: migrate to the map, then fall
		// through to the map-insert path below.
		t.migrateStrStoreToMap()
	}
	if t.strHash != nil {
		oldLen := len(t.strHash)
		t.strHash[s] = value
		if len(t.strHash) != oldLen {
			t.addStrKey(s, boxedKey)
		}
		return
	}
	// First string key on this table: create the inline store. Most
	// string-keyed tables only ever hold a key or two, so start at
	// capacity 2 unless a constructor hint promises more. However much it
	// promises, the map waits until skInline keys are really there: a
	// NewTableWithSize hint may be a guess.
	c := min(max(t.mapHint(0), 2), skInline)
	t.sstr = make(smallStrStore, 1, c)
	t.sstr[0] = strEntry{name: s, val: value}
	t.addStrKey(s, boxedKey)
}

// addStrKey records a newly-inserted string key in the ordered keys slice,
// reviving its dead-key tombstone if one already exists there. boxed, when it
// is a string Value, is the caller's already-boxed form of s and is stored
// as-is; otherwise s is boxed here, only on this new-key path.
func (t *Table) addStrKey(s string, boxed Value) {
	if t.deadKeys > 0 && t.reviveDeadStr(s) {
		return
	}
	if boxed.typ != typeString {
		boxed = NewString(s)
	}
	t.reuseOrAppendKey(boxed)
}

// migrateStrStoreToMap moves every entry from the inline string store into the
// strHash map and frees the store. Called when the inline store overflows.
func (t *Table) migrateStrStoreToMap() {
	sh := t.ensureStrHash()
	for i := range t.sstr {
		sh[t.sstr[i].name] = t.sstr[i].val
	}
	// Zero before dropping the store: a co-allocated inline backing
	// (tableBlock1/2) lives as long as the Table itself.
	clear(t.sstr[:cap(t.sstr)])
	t.sstr = nil
}

// reuseOrAppendKey inserts a new key into the ordered keys slice. If there is
// a dead (tombstone) slot the lowest-indexed one is overwritten in place,
// which bounds the slice length and prevents next()-based iteration from
// looping infinitely when new keys are added during traversal. Only appends if
// no dead slot exists. Taking the *first* dead slot is observable — it decides
// where the new key shows up in pairs() order — so the index-driven search
// below must pick the same slot the old linear scan did.
func (t *Table) reuseOrAppendKey(k Value) {
	if t.deadKeys > 0 {
		d := t.deadTracking()
		if d == nil {
			if len(t.keys) <= deadIndexThreshold {
				for i, hk := range t.keys {
					if _, alive := t.getKeyValue(hk); !alive && !t.movedSlots().has(hk) {
						t.keys[i] = k
						t.deadKeys--
						return
					}
				}
				t.appendKey(k)
				return
			}
			d = t.buildDeadIndex(k)
		}
		// d.scan is a lower bound on the first tombstone, so a bulk refill
		// walks t.keys once in total instead of once per inserted key.
		for i := d.scan; i < len(t.keys); i++ {
			if d.has(t.keys[i]) {
				d.remove(t.keys[i])
				t.keys[i] = k
				searched := i + 1 - d.scan
				d.scan = i + 1
				t.dropDeadKey()
				t.chargeMovedSlots(searched)
				return
			}
		}
	}
	t.appendKey(k)
}

// appendKey appends to the ordered keys slice, zeroing the old backing array
// if append had to grow it. A co-allocated inline backing (tableBlock1/2)
// lives as long as the Table, so the entries left in it after a realloc would
// keep pinning their keys; anything larger is ordinary garbage and the clear
// is a no-op cost bounded by skInline. While a ForEach reads the old array, the
// clear is left to it.
func (t *Table) appendKey(k Value) {
	old := t.keys
	if n := len(old); n == cap(old) {
		t.keysGrown = true
		// Up to skInline, grow in step with the inline string store, which has
		// as many entries. A large slice doubles instead of following append's
		// 1.25x taper, as growArrayForAppend does.
		grown := 0
		switch {
		case n < 2:
			grown = 2
		case n < skSmall:
			grown = skSmall
		case n < skInline:
			grown = skInline
		case n >= 1024:
			grown = 2 * n
		}
		if grown > 0 {
			t.keys = make([]Value, n, grown)
			copy(t.keys, old)
		}
	}
	t.keys = append(t.keys, k)
	if c := cap(old); c > 0 && c <= skInline && len(old) == c && !t.isWalked() {
		clear(old[:c])
	}
}

// isWalked reports whether a ForEach is reading t.keys, whose backing array must
// then not be compacted nor cleared.
func (t *Table) isWalked() bool {
	return atomic.LoadInt32(&t.walkers) != 0
}

// moveKeyOut accounts for integer key k having moved from the hash part to the
// array part, after its storage entry is gone: it removes the slot of k from the
// ordered keys if that is cheap, or else adds it to the movedSlots. The caller
// must finish with compactMovedSlots. The slot is not a tombstone, so deadKeys
// stays put.
func (t *Table) moveKeyOut(k int64) {
	kv := Value{typ: typeInt, n: uint64(k)}
	last := len(t.keys) - 1
	if last >= 0 && t.keys[last].RawEqual(kv) {
		t.keys[last] = Nil
		t.keys = t.keys[:last]
		return
	}
	if len(t.keys) <= shortKeys && t.movedSlots() == nil {
		for i, existing := range t.keys {
			if existing.RawEqual(kv) {
				keys := append(t.beginCompaction(), t.keys[:i]...)
				t.endCompaction(append(keys, t.keys[i+1:]...))
				return
			}
		}
		return
	}
	e := t.ensureExtra()
	if e.moved == nil {
		e.moved = &movedSlots{keys: make(map[int64]struct{})}
	}
	e.moved.keys[k] = struct{}{}
	if t.lowTomb == 0 || k < int64(t.lowTomb) {
		t.lowTomb = int32(k)
	}
}

// arrayCovers reports whether k is an integer key within the array part.
func (t *Table) arrayCovers(k Value) bool {
	return k.typ == typeInt && k.ival() >= 1 && k.ival() <= int64(len(t.array))
}

// compactMovedSlots drops the slots of moved keys once they make up half of the
// ordered keys, which pays for the pass, or if the list is short.
func (t *Table) compactMovedSlots() {
	if m := t.movedSlots(); m != nil && (len(t.keys) <= shortKeys || len(m.keys) >= len(t.keys)/2) {
		t.dropMovedSlots()
	}
}

// dropMovedSlots removes the slots of all moved keys from the ordered keys. The
// others keep their order but not their slots, which a traversal by next() does
// not mind: it continues from its key.
func (t *Table) dropMovedSlots() {
	m := t.movedSlots()
	keys := t.beginCompaction()
	for _, k := range t.keys {
		if !m.has(k) {
			keys = append(keys, k)
		}
	}
	t.endCompaction(keys)
}

// beginCompaction returns an empty slice to which the caller must append, in
// order, the entries of t.keys that are to stay, and then call endCompaction.
// It is on the same backing array, unless a ForEach is reading that.
func (t *Table) beginCompaction() []Value {
	if t.isWalked() {
		return make([]Value, 0, len(t.keys))
	}
	return t.keys[:0]
}

// endCompaction replaces the ordered keys with keys, which must not contain
// slots of moved keys any more.
func (t *Table) endCompaction(keys []Value) {
	if !t.isWalked() {
		// Zero the vacated tail: with a co-allocated inline backing those slots
		// live as long as the Table and would pin their keys.
		clear(t.keys[len(keys):])
	}
	t.keys = keys
	t.keyShifts++
	if m := t.movedSlots(); m != nil {
		if t.iterBound > 0 {
			t.iterBound -= m.iter
		}
		t.extra.moved = nil
	}
	if d := t.deadTracking(); d != nil {
		// Slot indices shifted, so the "no tombstone below here" bound is void.
		d.scan = 0
	}
}

// getKeyValue retrieves the value for a key from the appropriate hash map.
func (t *Table) getKeyValue(k Value) (Value, bool) {
	switch k.typ {
	case typeString:
		s := k.asString()
		if t.sstr != nil {
			if i := t.sstr.find(s); i >= 0 {
				return t.sstr[i].val, true
			}
			return Nil, false
		}
		if t.strHash == nil {
			return Nil, false
		}
		v, exists := t.strHash[s]
		return v, exists
	case typeInt:
		if t.intHash == nil {
			return Nil, false
		}
		v, exists := t.intHash[k.ival()]
		return v, exists
	default:
		if t.hash == nil {
			return Nil, false
		}
		v, exists := t.hash[hashKey(k)]
		return v, exists
	}
}

// tableDebugChecks enables checkInvariants. Off outside tests: the audit is
// quadratic in len(t.keys) and must never run on a mutation path.
var tableDebugChecks bool

// checkInvariants verifies the ordered-keys invariants documented on
// Table: no duplicate key, no live hash entry for an index of the array part,
// and deadKeys equal to the true tombstone count. All fail silently in production (an infinite pairs() loop, or missed key
// revivals), so tests flip tableDebugChecks on and call this after mutations.
// It is a no-op when the flag is off.
func (t *Table) checkInvariants() error {
	if !tableDebugChecks {
		return nil
	}
	dead, movedSeen := 0, 0
	m := t.movedSlots()
	for i, k := range t.keys {
		if k.IsNil() {
			dead++
			continue
		}
		for j := i + 1; j < len(t.keys); j++ {
			if t.keys[j].RawEqual(k) {
				return fmt.Errorf("duplicate key %v in keys slice at %d and %d", hashKey(k), i, j)
			}
		}
		if _, alive := t.getKeyValue(k); !alive {
			if m.has(k) {
				movedSeen++
				if !t.arrayCovers(k) {
					return fmt.Errorf("slot of moved key %d, but the array part does not cover it", k.ival())
				}
			} else {
				dead++
			}
			if k.typ == typeInt && k.ival() >= 1 && k.ival() <= math.MaxInt32 && (t.lowTomb == 0 || k.ival() < int64(t.lowTomb)) {
				return fmt.Errorf("lowTomb = %d, but there is a tombstone for %d", t.lowTomb, k.ival())
			}
		}
	}
	for _, k := range t.keys {
		if _, alive := t.getKeyValue(k); alive && k.typ == typeInt && k.ival() >= 1 && k.ival() <= int64(len(t.array)) {
			return fmt.Errorf("key %d is live in the hash part, but the array part covers it", k.ival())
		}
	}
	if m != nil && (len(m.keys) == 0 || len(m.keys) != movedSeen) {
		return fmt.Errorf("%d moved keys, but keys slice holds %d", len(m.keys), movedSeen)
	}
	if dead != t.deadKeys {
		return fmt.Errorf("deadKeys = %d, but keys slice holds %d tombstones", t.deadKeys, dead)
	}
	return nil
}

// Get retrieves a value from the table (raw access, no metamethods).
func (t *Table) Get(key Value) Value {
	if ws := t.weakBackend(); ws != nil {
		return ws.get(key)
	}
	if key.IsNil() {
		return Nil
	}

	// Check if it's an integer key (array range or integer hash)
	if key.IsNumber() {
		if i, ok := key.ToInt(); ok {
			if i >= 1 && int(i) <= len(t.array) {
				return t.array[i-1]
			}
			// Integer key outside array range — check integer hash
			if t.intHash != nil {
				if v, ok := t.intHash[i]; ok {
					return v
				}
			}
			return Nil
		}
	}

	// String keys: inline store first, then the string hash map.
	if key.typ == typeString {
		s := key.asString()
		if t.sstr != nil {
			if i := t.sstr.find(s); i >= 0 {
				return t.sstr[i].val
			}
			return Nil
		}
		if t.strHash != nil {
			if v, ok := t.strHash[s]; ok {
				return v
			}
		}
		return Nil
	}

	// General hash lookup (booleans, floats, tables, functions, etc.)
	if t.hash != nil {
		k := hashKey(key)
		if v, ok := t.hash[k]; ok {
			return v
		}
	}
	return Nil
}

// GetInt retrieves by integer key (1-based like Lua).
func (t *Table) GetInt(i int) Value {
	if ws := t.weakBackend(); ws != nil {
		return ws.get(NewInt(int64(i)))
	}
	if i >= 1 && i <= len(t.array) {
		return t.array[i-1]
	}
	if t.intHash != nil {
		if v, ok := t.intHash[int64(i)]; ok {
			return v
		}
	}
	return Nil
}

// GetString retrieves by string key.
func (t *Table) GetString(s string) Value {
	if ws := t.weakBackend(); ws != nil {
		return ws.get(NewString(s))
	}
	if t.sstr != nil {
		if i := t.sstr.find(s); i >= 0 {
			return t.sstr[i].val
		}
		return Nil
	}
	if t.strHash != nil {
		if v, ok := t.strHash[s]; ok {
			return v
		}
	}
	return Nil
}

// Set sets a value in the table (raw access, no metamethods).
// Returns an error for invalid keys (nil, NaN).
func (t *Table) Set(key, value Value) error {
	if ws := t.weakBackend(); ws != nil {
		return ws.set(key, value)
	}
	if key.IsNil() {
		return fmt.Errorf("table index is nil")
	}

	// Check for NaN. Decode the float before the self-compare: a raw bit
	// comparison (key.n != key.n) is always false and would admit NaN keys.
	if key.IsFloat() && key.fval() != key.fval() {
		return fmt.Errorf("table index is NaN")
	}

	// Check if it's an integer key (array part or integer hash)
	if key.IsNumber() {
		if i, ok := key.ToInt(); ok {
			if i >= 1 {
				idx := int(i)
				// If within current array bounds or extending by 1
				if idx <= len(t.array) {
					if value.IsNil() {
						t.array[idx-1] = Nil
						// Shrink array if trailing nils
						old := len(t.array)
						t.shrinkArray()
						t.releaseArrayIndices(old)
					} else {
						t.array[idx-1] = value
					}
					return nil
				} else if idx == len(t.array)+1 && !value.IsNil() {
					if t.updateIntHash(i, value) {
						return nil
					}
					// Extend array. Cap growth to bound runaway tables that
					// would otherwise reach Go's runtime.throw("out of memory")
					// from runtime.growslice (uncatchable by recover/pcall).
					if len(t.array) >= maxTableEntries {
						return fmt.Errorf("not enough memory")
					}
					t.growArrayForAppend()
					t.array = append(t.array, value)
					// Move any hash entries that now belong in array
					t.rehashToArray()
					return nil
				}
			}
			// Integer key outside array range — use integer hash
			t.setIntHash(i, value)
			return nil
		}
	}

	// String keys use the dedicated string hash map
	if key.typ == typeString {
		t.setStrHash(key.asString(), key, value)
		return nil
	}

	// Use general hash part (booleans, floats, tables, functions, etc.)
	t.setHash(key, hashKey(key), value)
	return nil
}

// MustSet is like Set but panics on error.
// For use in internal code and tests where the key is known to be valid.
func (t *Table) MustSet(key, value Value) {
	if err := t.Set(key, value); err != nil {
		panic(err)
	}
}

// SetInt sets by integer key (1-based).
func (t *Table) SetInt(i int, value Value) {
	if ws := t.weakBackend(); ws != nil {
		ws.set(NewInt(int64(i)), value)
		return
	}
	if i >= 1 && i <= len(t.array) {
		if value.IsNil() {
			t.array[i-1] = Nil
			old := len(t.array)
			t.shrinkArray()
			t.releaseArrayIndices(old)
		} else {
			t.array[i-1] = value
		}
		return
	}
	if i == len(t.array)+1 && !value.IsNil() {
		if t.updateIntHash(int64(i), value) {
			return
		}
		// Cap growth to bound runaway tables that would otherwise reach
		// Go's runtime.throw("out of memory") from runtime.growslice
		// (uncatchable by recover/pcall). SetInt has no error return so
		// raise via panic — the VM's ProtectedCall recover converts this
		// into a Lua error that pcall can catch.
		if len(t.array) >= maxTableEntries {
			panic("not enough memory")
		}
		t.growArrayForAppend()
		t.array = append(t.array, value)
		t.rehashToArray()
		return
	}
	t.setIntHash(int64(i), value)
}

// SetString sets by string key.
func (t *Table) SetString(s string, value Value) {
	if ws := t.weakBackend(); ws != nil {
		ws.set(NewString(s), value)
		return
	}
	t.setStrHash(s, Nil, value)
}

// replaceString assigns to an existing string key and reports whether it did.
// It only looks where a small table keeps its fields, so false does not mean
// the key is absent.
func (t *Table) replaceString(s string, value Value) bool {
	if i := t.sstr.find(s); i >= 0 && !value.IsNil() {
		t.sstr[i].val = value
		return true
	}
	return false
}

// setStringValue is SetString for callers that already hold the key in its
// boxed Value form (e.g. the interpreter's cached constant Values); it avoids
// re-boxing the key string when a new key is appended to t.keys. key must be
// a string Value.
func (t *Table) setStringValue(key, value Value) {
	if ws := t.weakBackend(); ws != nil {
		ws.set(key, value)
		return
	}
	t.setStrHash(key.asString(), key, value)
}

// RawSetArray sets an array slot directly without triggering shrinkArray.
// The index must be within the current array bounds (1 <= i <= len(array)).
// This is used by table.pack to fill pre-sized arrays that may contain nils.
func (t *Table) RawSetArray(i int, value Value) {
	if ws := t.weakBackend(); ws != nil {
		ws.set(NewInt(int64(i)), value)
		return
	}
	t.array[i-1] = value
}

// growArrayForAppend makes room for one more element in a full array part.
// Small arrays grow 4x (0→4→16→64), halving the realloc cascade for the
// common `t = {}; for i = 1, n do t[i] = v end` fill pattern; from there they
// double, as reference Lua's do. append's own policy tapers to 1.25x past 256
// elements, which copies and allocates about five times the final size over a
// long fill where doubling allocates twice it. Callers check maxTableEntries
// first, and the capacity never exceeds it, so the runaway OOM cap is
// unaffected. Note cap(t.array) is faintly observable via next(): integer keys
// in (len, cap] are treated as deleted former array slots rather than "invalid
// key to 'next'"; any append slack opens that window.
func (t *Table) growArrayForAppend() {
	if c := cap(t.array); len(t.array) == c {
		nc := c * 2
		if c < 64 {
			nc = max(c*4, 4)
		}
		na := make([]Value, len(t.array), min(nc, maxTableEntries))
		copy(na, t.array)
		t.array = na
	}
}

// ShrinkArray removes trailing nils from the array part.
func (t *Table) ShrinkArray() {
	old := len(t.array)
	t.shrinkArray()
	t.releaseArrayIndices(old)
}

// shrinkArray removes trailing nils from the array part. The caller must call
// releaseArrayIndices next; that is separate so that both can be inlined.
func (t *Table) shrinkArray() {
	for len(t.array) > 0 && t.array[len(t.array)-1].IsNil() {
		t.array = t.array[:len(t.array)-1]
	}
}

// releaseArrayIndices completes a shrinkArray of an array part of old elements.
//
// t.keys may hold a tombstone for a released index: the key was deleted from
// the hash part before the array part grew over it. A traversal at that index
// was in the array part, so next() must continue with the first hash key. But
// an index past the array part can be a hash key as well, and next() would
// continue after the tombstone and skip the live keys in front of it.
func (t *Table) releaseArrayIndices(old int) {
	if t.lowTomb != 0 && int(t.lowTomb) <= old && len(t.array) < old {
		t.dropIndexTombstones(old)
	}
}

// dropIndexTombstones removes the keys from all tombstones for the indices
// 1..n. Their slots remain, as tombstones without a key, so that no other key
// moves. It scans t.keys once for all of these indices, and lowTomb then rules
// out further scans until another key in that range is deleted from the hash
// part, so popping the elements of a stack one by one stays linear.
//
// Slots of moved keys are dropped altogether, as they would have been when the
// keys moved had that been cheap.
func (t *Table) dropIndexTombstones(n int) {
	if t.movedSlots() != nil {
		t.dropMovedSlots()
		if t.deadKeys == 0 {
			t.lowTomb = 0
			return
		}
	}
	d := t.deadTracking()
	low := int64(0)
	for i, k := range t.keys {
		if k.typ != typeInt || k.ival() < 1 || k.ival() > math.MaxInt32 {
			continue
		}
		if _, alive := t.getKeyValue(k); alive {
			continue
		}
		if k.ival() <= int64(n) {
			t.keys[i] = Nil
			if d != nil {
				d.remove(k)
			}
		} else if low == 0 || k.ival() < low {
			low = k.ival()
		}
	}
	t.lowTomb = int32(low)
}

// rehashToArray moves sequential integer keys from hash to array.
func (t *Table) rehashToArray() {
	for {
		// Respect the array-size cap. Promotion from the hash part must not
		// grow the array beyond maxTableEntries: leftover sequential keys stay
		// in the hash part (still reachable via the integer-hash get path),
		// preserving the len(t.array) <= maxTableEntries invariant that the
		// Set/SetInt append paths rely on to stay below Go's fatal-OOM ceiling.
		// promoteIntKeysTo caps its own sizing the same way and then drains
		// through here, so this is the single place the bound is enforced.
		if len(t.array) >= maxTableEntries {
			break
		}
		nextIdx := int64(len(t.array) + 1)
		// Check integer hash first (most common case)
		if t.intHash != nil {
			if v, ok := t.intHash[nextIdx]; ok && !v.IsNil() {
				t.array = append(t.array, v)
				delete(t.intHash, nextIdx)
				t.moveKeyOut(nextIdx)
				continue
			}
		}
		// Fall back to general hash (for legacy or float-that-is-integer keys)
		if t.hash != nil {
			if v, ok := t.hash[nextIdx]; ok && !v.IsNil() {
				t.array = append(t.array, v)
				delete(t.hash, nextIdx)
				t.moveKeyOut(nextIdx)
				continue
			}
		}
		break
	}
	t.compactMovedSlots()
}

// Len returns the length of the table (# operator).
// It returns a "border": an index n where t[n] is non-nil and t[n+1] is nil,
// or 0 when t[1] is nil. This matches Lua 5.4's luaH_getn.
func (t *Table) Len() int {
	if ws := t.weakBackend(); ws != nil {
		return ws.length()
	}
	n := len(t.array)
	if n == 0 {
		return 0
	}
	// Fast path: last element is non-nil → the border is at the end.
	if !t.array[n-1].IsNil() {
		// Lua 5.4 may extend the border into integer hash keys contiguous
		// after the array part.
		if t.GetInt(n + 1).IsNil() {
			return n
		}
		lo := n
		hi := n + 1
		maxInt := int(^uint(0) >> 1)
		for !t.GetInt(hi).IsNil() {
			lo = hi
			if hi > maxInt/2 {
				hi = maxInt
				break
			}
			hi *= 2
		}
		for hi-lo > 1 {
			mid := lo + (hi-lo)/2
			if t.GetInt(mid).IsNil() {
				hi = mid
			} else {
				lo = mid
			}
		}
		return lo
	}
	// Array slots can contain interior nils (e.g. constructors like
	// {nil, nil, {}, 2.5, nil}). Lua 5.4's behavior in these cases picks
	// a border near the end; scan backwards for the last non-nil entry.
	for i := n - 1; i >= 0; i-- {
		if !t.array[i].IsNil() {
			return i + 1
		}
	}
	return 0
}

// Delete removes a key from the table.
// Returns an error if the key is invalid (nil, NaN).
func (t *Table) Delete(key Value) error {
	return t.Set(key, Nil)
}

// Metatable returns the table's metatable.
func (t *Table) Metatable() LuaTable {
	return t.metatable
}

// SetMetatable sets the table's metatable.
// If the metatable has a __mode field, the table enters weak mode.
func (t *Table) SetMetatable(mt LuaTable) {
	if mt == nil {
		t.metatable = nil
		t.updateWeakMode()
		return
	}
	if tp, ok := mt.(*Table); ok && tp == nil {
		t.metatable = nil
		t.updateWeakMode()
		return
	}
	t.metatable = mt
	t.updateWeakMode()
}

// updateWeakMode parses __mode from the metatable and transitions the table
// between strong and weak storage as needed.
func (t *Table) updateWeakMode() {
	newMode := weakNone
	if t.metatable != nil {
		mode := t.metatable.Get(metaMode)
		if mode.IsString() {
			s := mode.AsString()
			hasK := strings.Contains(s, "k")
			hasV := strings.Contains(s, "v")
			if hasK && hasV {
				newMode = weakKeysValues
			} else if hasK {
				newMode = weakKeys
			} else if hasV {
				newMode = weakValues
			}
		}
	}

	if newMode == t.weakModeOf() {
		return
	}

	// Transition: tear down old mode, set up new mode.
	if t.weakModeOf() != weakNone {
		t.disableWeakMode()
	}
	if newMode != weakNone {
		t.enableWeakMode(newMode)
	}
	t.ensureExtra().weakMode = newMode
}

// enableWeakMode migrates all entries from normal storage to a weakStore.
func (t *Table) enableWeakMode(mode weakTableMode) {
	ws := newWeakStore(mode)

	// Migrate array entries.
	for i, v := range t.array {
		if !v.IsNil() {
			ws.set(NewInt(int64(i+1)), v)
		}
	}
	t.array = nil

	// Migrate hash entries (using the ordered keys slice for consistency).
	for _, k := range t.keys {
		if v, alive := t.getKeyValue(k); alive {
			ws.set(k, v)
		}
	}
	// Zero both inline stores through their capacity before dropping them: a
	// co-allocated backing (tableBlock1/2) lives as long as the Table, and a
	// weak table must not keep a strong reference to a key or value riding in
	// an abandoned slot — that would defeat the weak semantics outright.
	clear(t.sstr[:cap(t.sstr)])
	t.sstr = nil
	t.strHash = nil
	t.intHash = nil
	t.hash = nil
	clear(t.keys[:cap(t.keys)])
	t.keys = nil
	t.deadKeys = 0
	t.lowTomb = 0
	t.clearDeadTracking()
	if t.extra != nil {
		t.extra.moved = nil
	}

	// Publish the weak backend and register for the global sweep atomically
	// under the registry lock. sweepAllWeakTables() may run concurrently in a
	// *different* VM and read this table's extra.weak pointer; without the lock
	// that read races the pointer write here. weakStore internals
	// are already guarded by ws.mu — only the pointer swap needed protection.
	publishWeakBackend(t, ws)
}

// disableWeakMode migrates alive entries from weakStore back to normal storage.
func (t *Table) disableWeakMode() {
	ws := t.weakBackend()
	if ws == nil {
		return
	}

	pairs := ws.migrate()
	// Clear the weak backend pointer under the registry lock so a concurrent
	// cross-VM sweepAllWeakTables() never reads a torn extra.weak pointer. ws.migrate() above already drained entries under ws.mu, so
	// a sweep that observed the old pointer just sweeps an empty store.
	clearWeakBackend(t)

	for _, p := range pairs {
		t.Set(p.k, p.v)
	}
}

// Next implements the pairs() iterator.
// Given a key, returns (nextKey, nextValue, nil).
// If key is nil, returns the first pair.
// If no more pairs, returns (Nil, Nil, nil).
// Returns an error if the key is not found in the table.
// The hash part is traversed in insertion order so that next() is
// deterministic as long as the table is not modified.
// Array entries with nil values (holes) are skipped, matching Lua semantics.
func (t *Table) Next(key Value) (Value, Value, error) {
	if ws := t.weakBackend(); ws != nil {
		return ws.next(key)
	}
	if key.IsNil() {
		// Start iteration: snapshot the hash key count so that keys added
		// during traversal don't extend iteration indefinitely.
		t.iterBound = len(t.keys)
		if m := t.movedSlots(); m != nil {
			m.iter = len(m.keys)
		}
		// Start iteration: find first non-nil array entry
		if kv, vv, ok := t.nextArrayEntry(0); ok {
			return kv, vv, nil
		}
		// First live hash entry
		if kv, vv, ok := t.firstLiveHashEntry(); ok {
			return kv, vv, nil
		}
		t.iterBound = 0
		return Nil, Nil, nil
	}

	// Find current key and return next.
	// Only match array-part keys if the key is exactly an integer (not a
	// float that happens to represent an integer).  Lua 5.4's next() does
	// NOT coerce float keys — next(t, 1.0) errors even when t[1] exists.
	if key.IsInt() {
		if i := key.AsInt(); i >= 1 && int(i) <= len(t.array) {
			// Currently in array part — find next non-nil entry
			if kv, vv, ok := t.nextArrayEntry(int(i)); ok {
				return kv, vv, nil
			}
			// The array part is done. The hash part begins at its first slot,
			// see invariant (3).
			if kv, vv, ok := t.firstLiveHashEntry(); ok {
				return kv, vv, nil
			}
			// No more entries.
			t.iterBound = 0
			return Nil, Nil, nil
		}
		// The key may have been a valid array index before the array
		// shrank (trailing nils removed).  The Go slice retains its
		// capacity, so cap(t.array) reflects the former size.  If the
		// key falls within that range it was a legitimate array key
		// that was deleted; treat it as "past end of array" and
		// continue iteration into the hash part (or return nil).
		// If the key is itself a live hash entry (e.g. table.create
		// reserved an array but the key landed in the hash), advance
		// past it via nextHashAfter to avoid returning the same key
		// and looping forever.
		if i := key.AsInt(); i >= 1 && int(i) <= cap(t.array) {
			if kv, vv, ok := t.nextHashAfter(key); ok {
				return kv, vv, nil
			}
			if kv, vv, ok := t.firstLiveHashEntry(); ok {
				return kv, vv, nil
			}
			t.iterBound = 0
			return Nil, Nil, nil
		}
	}

	// Reject float keys that represent integer values.  Table storage
	// normalises such floats to integers (via hashKey), so a float like 0.0
	// would incorrectly match the stored integer key 0.  Lua 5.4's next()
	// treats float-typed keys as distinct from integer-typed keys.
	if key.IsFloat() {
		f := key.AsFloat()
		if i := int64(f); float64(i) == f {
			// This float equals an integer — it can never be a real key.
			return Nil, Nil, fmt.Errorf("invalid key to 'next'")
		}
	}

	// In hash part — find current key in ordered keys, return the next live one.
	if kv, vv, ok := t.nextHashAfter(key); ok {
		return kv, vv, nil
	}
	return Nil, Nil, fmt.Errorf("invalid key to 'next'")
}

// MustNext is like Next but panics on error.
// For use in internal code and tests where the key is known to be valid.
func (t *Table) MustNext(key Value) (Value, Value) {
	k, v, err := t.Next(key)
	if err != nil {
		panic(err)
	}
	return k, v
}

// nextArrayEntry returns the first non-nil array entry at or after index start
// (0-based). Returns the Lua key, value, and true if found.
func (t *Table) nextArrayEntry(start int) (Value, Value, bool) {
	for j := start; j < len(t.array); j++ {
		if !t.array[j].IsNil() {
			return NewInt(int64(j + 1)), t.array[j], true
		}
	}
	return Nil, Nil, false
}

// firstLiveHashEntry returns the first live (non-dead) hash entry, skipping
// tombstones left by deletions during iteration. Respects iterBound so that
// keys added during iteration are not visited.
func (t *Table) firstLiveHashEntry() (Value, Value, bool) {
	bound := len(t.keys)
	if t.iterBound > 0 && t.iterBound < bound {
		bound = t.iterBound
	}
	i := 0
	if m := t.movedSlots(); m != nil {
		for m.lead < bound && m.has(t.keys[m.lead]) {
			m.lead++
		}
		i = m.lead
	}
	for ; i < bound; i++ {
		k := t.keys[i]
		if v, alive := t.getKeyValue(k); alive {
			t.iterIdx = int32(i)
			return k, v, true
		}
	}
	return Nil, Nil, false
}

// nextHashAfter returns the next live hash entry after key k.
// If k exists and has no following live entries, returns (Nil, Nil, true).
// If k is not in t.keys, returns ok=false. The key may lie outside the current
// traversal window, for the window may be left over from another traversal; its
// step then ends the traversal, but the key is valid.
func (t *Table) nextHashAfter(k Value) (Value, Value, bool) {
	bound := len(t.keys)
	if t.iterBound > 0 && t.iterBound < bound {
		bound = t.iterBound
	}
	// Probe the cached slot of the entry the previous next() returned before
	// falling back to the linear search: a sequential pairs()/next() walk
	// always hits here, which makes a full traversal O(n) instead of O(n^2).
	//
	// Soundness rests on ordered-keys invariant (1) (see the Table doc
	// comment): t.keys never holds a key twice, so the RawEqual check below
	// proves this slot really is k's slot — there cannot be an earlier slot
	// holding an equal key whose successor would differ. Anything that
	// reintroduces duplicate keys silently breaks this cursor as well as
	// pairs() termination. The hint is otherwise unvalidated state (it is not
	// invalidated by mutation), so a miss must fall through to the full scan.
	if ci := int(t.iterIdx); ci >= 0 && ci < len(t.keys) && t.keys[ci].RawEqual(k) {
		return t.hashEntryAfterIdx(ci, bound)
	}
	for i := range t.keys {
		if !t.keys[i].RawEqual(k) {
			continue
		}
		return t.hashEntryAfterIdx(i, bound)
	}
	return Nil, Nil, false
}

// hashEntryAfterIdx returns the first live hash entry after position i in
// t.keys, recording its slot in iterIdx so the next call can skip the search.
// If no live entry follows, the hash traversal is complete: iterBound is reset
// and (Nil, Nil, true) is returned.
func (t *Table) hashEntryAfterIdx(i, bound int) (Value, Value, bool) {
	for j := i + 1; j < bound; j++ {
		nextK := t.keys[j]
		if v, alive := t.getKeyValue(nextK); alive {
			t.iterIdx = int32(j)
			return nextK, v, true
		}
	}
	t.iterBound = 0
	return Nil, Nil, true
}

// ForEach calls fn for each key-value pair in the table.
func (t *Table) ForEach(fn func(key, value Value) bool) {
	if ws := t.weakBackend(); ws != nil {
		ws.forEach(fn)
		return
	}
	for i, v := range t.array {
		if !v.IsNil() {
			if !fn(NewInt(int64(i+1)), v) {
				return
			}
		}
	}
	if len(t.keys) == 0 {
		return
	}
	// The callback may insert, which can reallocate t.keys: hence the index, and
	// a fresh look at t.keys in every step. It may also make keys change their
	// slots, by storing a new integer key or by clearing an element. The walk
	// then goes on in the old backing array, which being a walker preserves.
	//
	// That is only needed if there is an integer key to move, a slot of a moved
	// key still to drop, or a tombstone that a new key could take over. Without
	// those, no key present now changes its slot unless the callback adds keys,
	// which Lua does not permit during a traversal. Such a walk does not write
	// to the table, so that goroutines sharing one do not contend for it. The
	// counter is atomic since the others may read a table at once too.
	walked := len(t.intHash) > 0 || t.deadKeys > 0 || t.movedSlots() != nil
	if walked {
		atomic.AddInt32(&t.walkers, 1)
		first := t.keys
		defer func() {
			if atomic.AddInt32(&t.walkers, -1) == 0 && cap(first) <= skInline &&
				(cap(t.keys) == 0 || &first[0] != &t.keys[:1][0]) {
				clear(first[:cap(first)]) // see appendKey
			}
		}()
	}
	keys, shifts := t.keys, t.keyShifts
	for i := 0; ; i++ {
		if !walked || t.keyShifts == shifts {
			keys = t.keys
		}
		if i >= len(keys) {
			return
		}
		k := keys[i]
		if v, alive := t.getKeyValue(k); alive {
			if !fn(k, v) {
				return
			}
		}
	}
}
