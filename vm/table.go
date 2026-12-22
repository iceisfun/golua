package vm

import (
	"fmt"
	"math"
	"math/bits"
	"slices"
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
//	    lets a re-inserted key be appended a second time, breaking (1).
//
// Concretely: bump deadKeys on every live->dead transition, drop it on every
// dead->live revival and whenever a dead key leaves t.keys, and never probe
// liveness (getKeyValue) after the storage entry it probes has been removed.
// checkInvariants audits both properties in tests.
//
// Two optimizations now rest on those invariants and would fail silently if
// they were weakened, so weaken them nowhere:
//
//   - keySlot resolves a key to the ordered-keys slot it occupies — that is
//     how next() resumes a traversal from the key it was handed — and believes
//     a recorded slot as soon as that slot is found to hold the key. That is
//     only the right answer because (1) guarantees no *other* slot holds an
//     equal key whose successor would differ.
//   - on a long keys slice, tombstone revival and slot reuse go through the
//     slot index (see keyIndex), which maps each normalized key to a single
//     slot, so two slots holding the same key would make a revival or a delete
//     act on the wrong one. Its free list is built on the strength of (2),
//     which tells it how many tombstones to expect.
//
// A third invariant belongs to the array part:
//
//	(3) an ordered-keys entry for an integer k in 1..len(t.array) is never
//	    live in the hash part. A key lives in the array part or in the hash
//	    part, never in both, so an index the array covers can only appear in
//	    t.keys as a tombstone. Set/SetInt keep it by leaving a hash-resident
//	    index where it is instead of promoting it on a plain assignment, and
//	    the promotion paths tombstone the slots the array absorbs. It is what
//	    lets next() cross from the array part into the hash part without
//	    carrying any per-traversal state on the table. The other half is
//	    kept when the array shrinks: a tombstone for an index the array
//	    stops covering loses its key (orphanIndexTombstones), so next()
//	    reads that index as a former array position rather than resuming
//	    after a hash slot the traversal never visited. A keyless tombstone
//	    holds Nil, which is dead, matches no key, and is the one entry
//	    (1) allows more than once.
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
	iterBound int32            // keys-slice window a traversal may see (0 = no limit); atomic
	iterShape int32            // len(keys)+deadKeys when that window was opened; atomic
	iterCur   int32            // slot a traversal reached last, biased by one (0 = none); atomic
	noPromote int32            // intHash size at which array promotion was last declined
	liveFrom  int32            // every keys slot below this is a tombstone (see firstLiveHashEntry); atomic
	isThread  bool             // true if this table represents a coroutine thread
	intTombs  bool             // t.keys may hold a tombstone for an integer key >= 1 (see orphanIndexTombstones)
	keysGrown bool             // t.keys has outgrown its first allocation, so its capacity is no hint (see mapHint)
	metatable LuaTable         // per-table metatable for operator/event overrides
	extra     *tableExtra      // lazily allocated; holds rarely-used thread/weak state
	kidx      unsafe.Pointer   // *keyIndex, read and written atomically; nil until a lookup needs one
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
}

// deadIndexThreshold is the t.keys length up to which tombstone handling stays
// index-free. On a short keys slice a linear scan — for a re-inserted key's own
// tombstone, or for the first dead slot a new key can take — is cheaper than
// building the slot index, and it keeps small tables, the overwhelming
// majority, allocating exactly as they always have. Past it, the first insert
// that has to consult the tombstones, or the first promotion that has to turn
// a key in the middle of t.keys into one, builds the slot index (see keyIndex)
// and keeps it. A variable only so that tests can force either path and check
// the two agree on the (observable) slot each insert takes; never written
// outside tests.
var deadIndexThreshold = 32

// markDeadStr/markDeadInt/markDeadOther record a live->dead transition in the
// slot index's free list, if the table keeps one. They must be called at every
// site that increments deadKeys, after the increment, using the same normalized
// key form the storage map uses.
func (t *Table) markDeadStr(s string) {
	if x := t.keyTracking(); x != nil && x.freeValid {
		slot, ok := x.str[s]
		t.noteDeadSlot(x, slot, ok)
	}
}

func (t *Table) markDeadInt(k int64) {
	if x := t.keyTracking(); x != nil && x.freeValid {
		slot, ok := x.ints[k]
		t.noteDeadSlot(x, slot, ok)
	}
}

func (t *Table) markDeadOther(hk any) {
	if x := t.keyTracking(); x != nil && x.freeValid {
		slot, ok := x.other[hk]
		t.noteDeadSlot(x, slot, ok)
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
//
// On a short keys slice the slot is found by scanning. On a long one the slot
// index answers, and is built here if no traversal has built it yet: the scan
// it replaces would otherwise be repeated by every insert that follows a
// delete, which makes the ordinary FIFO-queue and growing-set idioms quadratic.
// A revival leaves the free list alone; the slot's entry there goes stale and
// is discarded when it surfaces.
func (t *Table) reviveDeadStr(s string) bool {
	x := t.keyTracking()
	if x == nil {
		// Probe the first few slots directly before paying to build the index:
		// a short-lived delete/re-insert of a key near the front stays
		// index-free.
		for i, n := 0, min(len(t.keys), deadIndexThreshold); i < n; i++ {
			if hk := t.keys[i]; hk.typ == typeString && hk.asString() == s {
				t.slotRevived(i)
				return true
			}
		}
		if len(t.keys) <= deadIndexThreshold {
			return false
		}
		x = t.buildKeyIndex()
	}
	if slot, ok := x.str[s]; ok && int(slot) < len(t.keys) {
		if hk := t.keys[slot]; hk.typ == typeString && hk.asString() == s {
			t.slotRevived(int(slot))
			return true
		}
	}
	return false
}

func (t *Table) reviveDeadInt(k int64) bool {
	x := t.keyTracking()
	if x == nil {
		for i, n := 0, min(len(t.keys), deadIndexThreshold); i < n; i++ {
			if hk := t.keys[i]; hk.typ == typeInt && hk.ival() == k {
				t.slotRevived(i)
				return true
			}
		}
		if len(t.keys) <= deadIndexThreshold {
			return false
		}
		x = t.buildKeyIndex()
	}
	if slot, ok := x.ints[k]; ok && int(slot) < len(t.keys) {
		if hk := t.keys[slot]; hk.typ == typeInt && hk.ival() == k {
			t.slotRevived(int(slot))
			return true
		}
	}
	return false
}

func (t *Table) reviveDeadOther(keyValue Value, hk any) bool {
	x := t.keyTracking()
	if x == nil {
		for i, n := 0, min(len(t.keys), deadIndexThreshold); i < n; i++ {
			if t.keys[i].RawEqual(keyValue) {
				t.slotRevived(i)
				return true
			}
		}
		if len(t.keys) <= deadIndexThreshold {
			return false
		}
		x = t.buildKeyIndex()
	}
	if slot, ok := x.other[hk]; ok && int(slot) < len(t.keys) && t.keys[slot].RawEqual(keyValue) {
		t.slotRevived(int(slot))
		return true
	}
	return false
}

// firstFreeSlot returns the lowest-numbered tombstone slot in t.keys, the one
// the linear scan in reuseOrAppendKey would pick, taking it off the free list.
// Entries whose slot has since been revived, reused or cut off the end of the
// slice are discarded on the way. ok=false means the free list holds no
// tombstone at all.
func (t *Table) firstFreeSlot(x *keyIndex) (int, bool) {
	if !x.freeValid {
		t.buildFreeSlots(x)
	}
	for len(x.free) > 0 {
		slot := int(x.popFree())
		if slot < len(t.keys) {
			if _, alive := t.getKeyValue(t.keys[slot]); !alive {
				return slot, true
			}
		}
	}
	return -1, false
}

// buildFreeSlots fills the free list from a scan of t.keys, which stops as
// soon as all deadKeys tombstones have been found. The slots come out in
// ascending order, which is already a valid min-heap. Once built, the list is
// kept current by every live->dead transition for as long as the index lives,
// so this runs once per index rather than once per burst of deletes.
func (t *Table) buildFreeSlots(x *keyIndex) {
	x.free = x.free[:0]
	for i := 0; i < len(t.keys) && len(x.free) < t.deadKeys; i++ {
		if _, alive := t.getKeyValue(t.keys[i]); !alive {
			x.free = append(x.free, int32(i))
		}
	}
	x.freeValid = true
}

// noteDeadSlot adds a slot that has just become a tombstone to the free list.
// ok=false means the index had no slot for the key, which its maintenance
// rules out; the list is then marked for a rebuild rather than trusted.
//
// Entries are never removed when a slot is revived, so a key deleted and
// re-inserted over and over would grow the list without bound. Once stale
// entries outnumber the tombstones, the list is pruned back to exactly the
// tombstone slots. A prune discards more than half the list, so the pushes
// that piled the stale entries up pay for it.
func (t *Table) noteDeadSlot(x *keyIndex, slot int32, ok bool) {
	if !ok {
		x.free = nil
		x.freeValid = false
		return
	}
	if len(x.free) >= 2*t.deadKeys+16 {
		t.pruneFreeSlots(x)
	}
	x.pushFree(slot)
}

// pruneFreeSlots drops every free-list entry whose slot is no longer a
// tombstone, and any duplicate, leaving the list sorted (and so a valid heap).
func (t *Table) pruneFreeSlots(x *keyIndex) {
	w := 0
	for _, slot := range x.free {
		if int(slot) < len(t.keys) {
			if _, alive := t.getKeyValue(t.keys[slot]); !alive {
				x.free[w] = slot
				w++
			}
		}
	}
	x.free = x.free[:w]
	slices.Sort(x.free)
	x.free = slices.Compact(x.free)
}

// keyIndex maps an ordered-keys entry to the slot it occupies, so that next()
// can resume a traversal from the key it was handed without scanning t.keys.
// It is golua's stand-in for the way reference Lua recovers the same position
// by re-hashing the key (luaH_next/findindex in ltable.c): t.keys is an
// ordered slice with no lookup structure of its own, so one is kept beside it.
//
// It mirrors the storage split — string and integer keys stay unboxed — and is
// built lazily, by the operations that would otherwise have to find a key's
// slot by scanning, and only on a keys slice long enough for that to matter:
//
//   - a traversal whose cursor hint stops answering (slotForTraversal);
//   - an insert into a table holding tombstones, which must find either the
//     inserted key's own tombstone or the first dead slot it can take
//     (reviveDead*, reuseOrAppendKey);
//   - a promotion that moves a hash-resident integer key out of the middle of
//     t.keys into the array part (removeLiveKey).
//
// Each of those scans is O(len(t.keys)) and is repeated by every operation of
// its kind, so leaving them unindexed makes a table that is walked by nested
// loops, used as a FIFO queue or a growing set, or filled evens-then-odds
// quadratic in its size. A table that is only filled and read never builds
// one, allocates nothing for one, and pays nothing to keep one in step.
//
// Once built, the mutation paths that own t.keys keep it current in O(1) per
// key (appendKey, takeKeySlot, removeLiveKey) for as long as the table lives;
// the bulk operations that renumber slots wholesale drop it instead, and the
// next operation that needs it rebuilds it. It must stay exact: an insert
// believes a miss, so an index that lost a key would let that key be appended
// a second time. checkInvariants audits it against t.keys.
//
// It also carries the free list, a min-heap of tombstone slots, which hands
// reuseOrAppendKey the lowest-numbered dead slot — the same slot the linear
// scan picks, so the index changes no iteration order. The list is built on
// the first reuse that needs it and then kept current by every live->dead
// transition (markDead*, removeLiveKey). A revival does not remove its slot's
// entry; the entry is recognised as stale, and discarded, when it surfaces.
//
// The maps are published through an atomic pointer because a traversal may
// build them, and several goroutines may traverse a shared table at once. The
// free list is touched only by mutations, which already require exclusive
// access to the table.
type keyIndex struct {
	str   map[string]int32 // slot of each string key
	ints  map[int64]int32  // slot of each integer key
	other map[any]int32    // slot of each bool/float/pointer key, in hashKey form

	free      []int32 // min-heap of tombstone slots; may hold stale entries
	freeValid bool    // free covers every tombstone; false until first needed
}

// pushFree adds slot to the free-list heap.
func (x *keyIndex) pushFree(slot int32) {
	h := append(x.free, slot)
	for i := len(h) - 1; i > 0; {
		p := (i - 1) / 2
		if h[p] <= h[i] {
			break
		}
		h[p], h[i] = h[i], h[p]
		i = p
	}
	x.free = h
}

// popFree removes and returns the smallest slot on the free-list heap, which
// must not be empty.
func (x *keyIndex) popFree() int32 {
	h := x.free
	top := h[0]
	n := len(h) - 1
	h[0] = h[n]
	h = h[:n]
	for i := 0; ; {
		c := 2*i + 1
		if c >= n {
			break
		}
		if c+1 < n && h[c+1] < h[c] {
			c++
		}
		if h[i] <= h[c] {
			break
		}
		h[i], h[c] = h[c], h[i]
		i = c
	}
	x.free = h
	return top
}

// keyIndexThreshold is the t.keys length below which slot lookup stays
// index-free. On a short keys slice the scan beats building and probing maps,
// so the overwhelming majority of tables never build an index even when they
// are iterated. A variable only so that tests can force either path and check
// the two agree; never written outside tests.
var keyIndexThreshold = 16

func (x *keyIndex) set(k Value, slot int) {
	switch k.typ {
	case typeString:
		if x.str == nil {
			x.str = make(map[string]int32)
		}
		x.str[k.asString()] = int32(slot)
	case typeInt:
		if x.ints == nil {
			x.ints = make(map[int64]int32)
		}
		x.ints[k.ival()] = int32(slot)
	default:
		if x.other == nil {
			x.other = make(map[any]int32)
		}
		x.other[hashKey(k)] = int32(slot)
	}
}

func (x *keyIndex) remove(k Value) {
	switch k.typ {
	case typeString:
		delete(x.str, k.asString())
	case typeInt:
		delete(x.ints, k.ival())
	default:
		if x.other != nil {
			delete(x.other, hashKey(k))
		}
	}
}

// lookup returns the slot recorded for k, if the index holds one. The caller
// must still confirm that the slot holds k.
func (x *keyIndex) lookup(k Value) (int, bool) {
	switch k.typ {
	case typeString:
		s, ok := x.str[k.asString()]
		return int(s), ok
	case typeInt:
		s, ok := x.ints[k.ival()]
		return int(s), ok
	default:
		if x.other == nil {
			return 0, false
		}
		s, ok := x.other[hashKey(k)]
		return int(s), ok
	}
}

// keyTracking returns the table's slot index if one has been built, or nil.
// The three accessors here use the raw atomic pointer routines rather than
// atomic.Pointer[keyIndex]: the generic wrapper's methods take the address of
// the field without the //go:noescape annotation the raw ones carry, which
// makes the whole Table escape at every call site that touches the index.
func (t *Table) keyTracking() *keyIndex {
	return (*keyIndex)(atomic.LoadPointer(&t.kidx))
}

// dropKeyIndex discards the slot index, free list included. The bulk
// operations that renumber or empty t.keys wholesale (promoteIntKeysTo
// compacting it, dropAllDeadKeys and weak-mode teardown emptying it) call it:
// dropping once is O(1), and the next operation that needs an index rebuilds
// it, which costs no more than the bulk operation that dropped it.
func (t *Table) dropKeyIndex() {
	atomic.StorePointer(&t.kidx, nil)
}

// buildKeyIndex records every ordered-keys slot in a fresh index and publishes
// it, leaving the free list to be built when a reuse first needs it. Called at
// most once per index: the CAS lets two goroutines that start traversing the
// same fresh table race to build one without either losing an entry, since
// both build the same mapping from the same keys slice. A mutation that builds
// one has the table to itself.
func (t *Table) buildKeyIndex() *keyIndex {
	x := &keyIndex{}
	for i, k := range t.keys {
		if k.typ != typeNil { // a keyless tombstone (orphanSlot) has no key to index
			x.set(k, i)
		}
	}
	if !atomic.CompareAndSwapPointer(&t.kidx, nil, unsafe.Pointer(x)) {
		if cur := t.keyTracking(); cur != nil {
			return cur
		}
	}
	return x
}

// keySlot returns the ordered-keys slot holding k — live entry or tombstone —
// or ok=false when the table has no slot for k at all. It is the lookup for
// the promotion paths (removeLiveKey); traversal steps use slotForTraversal.
//
// Each way of answering is confirmed against t.keys before it is believed:
//
//   - the last slot, which is where a descending fill t[n], ..., t[2] leaves
//     the key its final store t[1] drains next, every time;
//   - the cursor hint, which costs nothing to be wrong about;
//   - the slot index, built here on a long keys slice. A fill that leaves
//     hash-resident keys in the middle of t.keys — evens then odds is the
//     plain example — drains one of them per store, so a scan here would be
//     repeated for every key the array absorbs;
//   - the scan, for a short keys slice, and whenever all of the above miss.
//
// The scan deliberately covers the whole slice rather than a traversal window:
// the key must be found whatever window an earlier, abandoned traversal left
// behind.
func (t *Table) keySlot(k Value) (int, bool) {
	if n := len(t.keys); n > 0 && t.keys[n-1].RawEqual(k) {
		return n - 1, true
	}
	if c := int(atomic.LoadInt32(&t.iterCur)) - 1; c >= 0 && c < len(t.keys) && t.keys[c].RawEqual(k) {
		return c, true
	}
	x := t.keyTracking()
	if x == nil && len(t.keys) > deadIndexThreshold {
		x = t.buildKeyIndex()
	}
	if slot, ok := t.indexedSlot(k, x); ok {
		return slot, true
	}
	return t.scanForSlot(k)
}

// indexedSlot answers from the slot index, confirming the slot it names really
// holds k. A nil index, a key the index has never seen, and a slot whose key
// has since changed all read the same way: no answer, fall through.
func (t *Table) indexedSlot(k Value, x *keyIndex) (int, bool) {
	if x == nil {
		return -1, false
	}
	if slot, ok := x.lookup(k); ok && slot < len(t.keys) && t.keys[slot].RawEqual(k) {
		return slot, true
	}
	return -1, false
}

// scanForSlot is the answer of last resort: a linear walk of the whole ordered
// keys slice. It is what every other path is measured against, and what makes
// them all safe to be wrong.
func (t *Table) scanForSlot(k Value) (int, bool) {
	for i, existing := range t.keys {
		if existing.RawEqual(k) {
			return i, true
		}
	}
	return -1, false
}

// slotForTraversal resolves the key a traversal step was handed: the same
// answer as keySlot, but it builds the slot index the first time the cursor
// hint fails to produce one.
//
// That is the traversal's whole trigger, and it is what keeps the index off
// the tables that do not need it. One walk over a table, however long, keeps
// hitting its own hint and never builds an index at all — so an ordinary
//
//	for k, v in pairs(t)
//
// over a table of any size costs no memory and no work beyond what the cursor
// alone cost. The hint stops answering exactly when more than one traversal is
// live over the table (nested loops, two goroutines, a walk resumed from a key
// that came from somewhere else), and that is precisely the case where a scan
// of t.keys per step would make every walk quadratic. So no traversal pays for
// the index unless it needs it.
func (t *Table) slotForTraversal(k Value) (int, bool) {
	if c := int(atomic.LoadInt32(&t.iterCur)) - 1; c >= 0 && c < len(t.keys) && t.keys[c].RawEqual(k) {
		return c, true
	}
	x := t.keyTracking()
	if x == nil && len(t.keys) > keyIndexThreshold {
		x = t.buildKeyIndex()
	}
	if slot, ok := t.indexedSlot(k, x); ok {
		return slot, true
	}
	return t.scanForSlot(k)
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

// maxTablePrealloc caps how many slots NewTableWithSize will eagerly reserve
// from a caller-supplied size hint (e.g. table.create(narr, nrec) or a large
// table-constructor count). The hint is advisory — its only purpose is to skip
// the geometric realloc cascade while the table fills — and that benefit is
// fully amortized within a few tens of thousands of entries. Reference Lua can
// "honor" an enormous hint almost for free because it relies on lazy page
// commit; Go's make() zero-fills the whole backing store immediately, so an
// unbounded hint becomes an unbounded resident allocation that the runtime
// aborts on fatally (uncatchable by pcall). Clamping the *prealloc* well below
// maxTableEntries keeps a single huge hint to a few MB and keeps a flood of
// adversarial pcall(table.create, huge) calls comfortably ahead of GC, while a
// table that genuinely fills past this point simply grows on demand (paying the
// realloc as it goes, exactly as an un-presized table would) up to the
// maxTableEntries ceiling. 1<<16 ≈ 65536 slots ≈ 2.6MB at 40B/Value.
const maxTablePrealloc = 1 << 16

// NewEmptyTable creates a new empty table. Like NewNativeFunc it must not be
// inlined, so that a table made for a package-level variable is on the heap.
//
//go:noinline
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
	// narray/nhash are advisory preallocation hints. Clamp them to
	// maxTablePrealloc before any make(): a caller-supplied hint (e.g.
	// table.create(1<<29), or a giant table-constructor count) must never turn
	// into a multi-gigabyte Go backing-array allocation. Go's make zero-fills
	// the whole backing store even at len 0, forcing every page resident, so an
	// unclamped huge hint triggers runtime.throw("out of memory") — a fatal,
	// pcall-uncatchable abort. The table still grows on demand (and raises a
	// catchable "not enough memory" once it reaches the maxTableEntries ceiling).
	if narray > maxTablePrealloc {
		narray = maxTablePrealloc
	}
	if nhash > maxTablePrealloc {
		nhash = maxTablePrealloc
	}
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
	if c := cap(old); c <= skInline {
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
	moved := false
	for k, v := range t.intHash {
		if k >= 1 && k <= int64(n) && !v.IsNil() {
			t.array[k-1] = v
			delete(t.intHash, k)
			t.removeLiveKey(Value{typ: typeInt, n: uint64(k)})
			moved = true
		}
	}
	for k, v := range t.hash {
		if ik, ok := k.(int64); ok && ik >= 1 && ik <= int64(n) && !v.IsNil() {
			t.array[ik-1] = v
			delete(t.hash, k)
			t.removeLiveKey(Value{typ: typeInt, n: uint64(ik)})
			moved = true
		}
	}
	if moved {
		t.dropAllDeadKeys()
	}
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

// updateHashResidentInt stores value under integer key i if — and only if — i
// already has a live entry in the hash part, and reports whether it did.
//
// Both array-append paths consult it before growing the array over index i. A
// key that already lives in the hash part keeps its ordered-keys slot rather
// than being promoted into the array, which is what upholds invariant (3):
// no live ordered-keys entry for an index the array covers. That is also what
// reference Lua does, where a node key moves into the array part only during a
// rehash. The entry keeps its iteration position, so a traversal in flight
// over it is undisturbed.
//
// Cheap on the paths that matter: an array-only table has both maps nil, so
// this is two nil checks — and it replaces the setIntHash(i, Nil) probe the
// promote-then-clear code did immediately afterwards anyway.
func (t *Table) updateHashResidentInt(i int64, value Value) bool {
	if t.intHash != nil {
		if _, ok := t.intHash[i]; ok {
			t.intHash[i] = value
			return true
		}
	}
	if t.hash != nil {
		if _, ok := t.hash[i]; ok {
			t.hash[i] = value
			return true
		}
	}
	return false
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
				if k >= 1 {
					t.intTombs = true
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
	size := denseArraySize(&nums, total)
	if size <= len(t.array) {
		t.noPromote = int32(n)
		return
	}
	t.promoteIntKeysTo(size)
}

// denseArraySize is reference Lua's computesizes: the largest power-of-two
// array size that would be more than half occupied, given total candidate keys
// of which nums[b] satisfy 2^(b-1) < k <= 2^b. Sizes past maxTableEntries are
// never considered, so the len(t.array) <= maxTableEntries invariant the append
// paths rely on to stay clear of Go's fatal OOM still holds.
func denseArraySize(nums *[64]int, total int) int {
	size, sum, twoToB := 0, 0, 1
	for b := 0; b < len(nums) && twoToB/2 < total && twoToB <= maxTableEntries; b++ {
		sum += nums[b]
		if sum > twoToB/2 {
			size = twoToB
		}
		twoToB *= 2
	}
	return size
}

// sparseArrayMin is the array length from which an append that finds the
// array full checks whether what fills it is mostly holes. Below it the holes
// are cheaper to keep (1.5 MB at most) than hash entries are to use.
// A variable only so that tests can lower it; never written outside tests.
var sparseArrayMin = 1 << 16

// demoteSparseArray is the opposite of maybePromoteIntKeys, and reference
// Lua's rehash does both at once. A queue that pushes at t[tail] and clears
// t[head] without ever draining leaves its array part full of holes: only
// trailing nils are cut off, so the array covers every index the queue has
// ever used, grows with the number of pushes rather than the number of
// elements, and ends in "not enough memory" with a handful of them live.
//
// When a full array is less than a quarter occupied, keep the prefix that is
// dense enough to deserve an array and move the rest to the hash part, in
// ascending order. Reports whether it did; the caller's key, just past the old
// array, then belongs in the hash part as well.
//
// This happens only on an insert of a new key, which the manual forbids during
// a traversal. A traversal parked on an index deleted before the move gets
// "invalid key to 'next'", as it does from reference Lua's rehash.
//
// Cost: one pass over an array that would otherwise be copied whole to grow,
// and a dense one is recognised a quarter of the way in.
func (t *Table) demoteSparseArray() bool {
	old := t.array
	live, limit := 0, len(old)/4
	for i := range old {
		if !old[i].IsNil() {
			if live++; live >= limit {
				return false
			}
		}
	}
	var nums [64]int
	for i := range old {
		if !old[i].IsNil() {
			nums[bits.Len64(uint64(i))]++
		}
	}
	// More than half occupied, with under a quarter live, puts size below
	// half of len(old).
	size := denseArraySize(&nums, live)
	for size > 0 && old[size-1].IsNil() {
		size--
	}
	for !old[size].IsNil() { // stops at a hole, of which there are plenty
		size++
	}
	t.array = append([]Value(nil), old[:size]...)
	t.releaseArrayIndices(len(old))
	// The moved keys are sparse by construction: hold promotion off while they
	// go in, and until the hash part has outgrown them.
	t.noPromote = math.MaxInt32
	for i := size; i < len(old); i++ {
		if !old[i].IsNil() {
			t.setIntHash(int64(i+1), old[i])
		}
	}
	t.noPromote = int32(len(t.intHash))
	return true
}

// promoteIntKeysTo grows the array part to size (holes allowed) and moves
// every integer key in 1..size out of the hash part, rewriting t.keys in a
// single pass: every live hash key is recorded there, so the same pass both
// migrates the values and drops the promoted keys' slots.
func (t *Table) promoteIntKeysTo(size int) {
	newArr := make([]Value, size)
	copy(newArr, t.array)
	t.array = newArr

	w := 0
	for _, kv := range t.keys {
		if kv.typ == typeInt {
			if k := kv.ival(); k >= 1 && k <= int64(size) {
				v, ok := t.intHash[k]
				if ok {
					delete(t.intHash, k)
				} else if t.hash != nil {
					// Defensive: a float-keyed insert that normalized to an
					// integer can live in the general hash (rehashToArray
					// handles the same case).
					if v, ok = t.hash[k]; ok {
						delete(t.hash, k)
					}
				}
				if ok {
					t.array[k-1] = v
				} else {
					// A tombstone: its slot goes and the array slot stays a
					// hole, so the key stays invisible, but deadKeys must
					// follow.
					t.deadKeys--
				}
				continue // the key now lives in the array part
			}
		}
		t.keys[w] = kv
		w++
	}
	// Zero the vacated tail: with a co-allocated inline backing those slots
	// live as long as the Table and would pin their keys.
	clear(t.keys[w:])
	t.keys = t.keys[:w]
	// The compaction shifted slot indices, which invalidates every recorded
	// slot and the free list with them. Dropping the index is O(1); the next
	// operation that needs one rebuilds it, and one that never comes never
	// pays. This runs only at integer-hash doubling points, so the rebuild is
	// amortized over the inserts that provoked it.
	t.dropKeyIndex()
	atomic.StoreInt32(&t.liveFrom, 0)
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
	// table.create hint may be a guess.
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
		x := t.keyTracking()
		if x == nil {
			if len(t.keys) <= deadIndexThreshold {
				for i, hk := range t.keys {
					if _, alive := t.getKeyValue(hk); !alive {
						t.takeKeySlot(i, hk, k)
						return
					}
				}
				t.appendKey(k)
				return
			}
			x = t.buildKeyIndex()
		}
		// The free list yields the lowest tombstone slot in O(log n), however
		// the deletes and inserts are interleaved.
		if i, ok := t.firstFreeSlot(x); ok {
			t.takeKeySlot(i, t.keys[i], k)
			return
		}
	}
	t.appendKey(k)
}

// appendKey appends to the ordered keys slice, zeroing the old backing array
// if append had to grow it. A co-allocated inline backing (tableBlock1/2)
// lives as long as the Table, so the entries left in it after a realloc would
// keep pinning their keys; anything larger is ordinary garbage and the clear
// is a no-op cost bounded by skInline.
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
	if c := cap(old); c > 0 && c <= skInline && len(old) == c {
		clear(old[:c])
	}
	// Keep an existing slot index current; never build one here. A table
	// nobody iterates must not pay for an index it will never read, which is
	// why the build lives on the traversal path alone.
	if x := t.keyTracking(); x != nil {
		x.set(k, len(t.keys)-1)
	}
}

// takeKeySlot overwrites the tombstone slot i, held by key old, with the new
// key k, keeping the slot index in step. The slot number does not change, so
// an in-flight traversal keeps its position.
func (t *Table) takeKeySlot(i int, old, k Value) {
	t.keys[i] = k
	if x := t.keyTracking(); x != nil {
		x.remove(old)
		x.set(k, i)
	}
	t.slotRevived(i)
}

// slotRevived records that tombstone slot i has just become live again, by a
// revival or by a new key taking it over.
func (t *Table) slotRevived(i int) {
	t.deadKeys--
	if int(atomic.LoadInt32(&t.liveFrom)) > i {
		atomic.StoreInt32(&t.liveFrom, int32(i))
	}
}

// removeLiveKey retires the ordered-keys slot of a key whose value has just
// moved into the array part. Used by rehashToArray and absorbHashIndices: the
// caller has already deleted the hash entry, so the slot must stop counting as
// live — either by disappearing (when it is the last slot) or by becoming a
// tombstone, which is what upholds invariant (3).
//
// Deliberately storage-independent: it must not probe liveness with
// getKeyValue, because the caller invalidated that probe by deleting the map
// entry first. An earlier version did, so every promotion decremented deadKeys
// for a key that was never a tombstone. That drove deadKeys negative, disabled
// the tombstone-revival scans, and let a re-inserted key be appended to
// t.keys a second time — a duplicate key makes next() return a key as its own
// successor and pairs() spins forever.
func (t *Table) removeLiveKey(k Value) {
	i, ok := t.keySlot(k)
	if !ok {
		return
	}
	if i == len(t.keys)-1 {
		// The tail: drop the slot outright. Nothing is renumbered, so the
		// slot index stays valid, and a drain that consumes keys in reverse
		// insertion order — the descending fill t[n], t[n-1], ..., t[1], whose
		// final store promotes the whole hash part into the array — leaves an
		// empty keys slice behind exactly as the old splice did.
		if x := t.keyTracking(); x != nil {
			x.remove(k)
		}
		t.keys[i] = Nil // drop the reference the shortened slice still pins
		t.keys = t.keys[:i]
		return
	}
	// Otherwise leave the slot where it is and let it become a tombstone. The
	// key's value now lives in the array part, so getKeyValue already reads
	// the slot as dead and only the count has to follow. Splicing instead
	// would renumber every later slot: a copy per promoted key (quadratic over
	// an ascending drain) and a slot index invalidated wholesale each time.
	// reuseOrAppendKey hands the slot to the next new key.
	t.deadKeys++
	t.intTombs = true
	if x := t.keyTracking(); x != nil && x.freeValid {
		t.noteDeadSlot(x, int32(i), true)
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

// checkInvariants verifies the two ordered-keys invariants documented on
// Table: no duplicate key, and deadKeys equal to the true tombstone count.
// Both fail silently in production (an infinite pairs() loop, or missed key
// revivals), so tests flip tableDebugChecks on and call this after mutations.
// It is a no-op when the flag is off.
func (t *Table) checkInvariants() error {
	if !tableDebugChecks {
		return nil
	}
	dead, keyless := 0, 0
	for i, k := range t.keys {
		if k.typ == typeNil {
			// A keyless tombstone (orphanSlot): dead, and never a duplicate.
			dead++
			keyless++
			continue
		}
		for j := i + 1; j < len(t.keys); j++ {
			if t.keys[j].RawEqual(k) {
				return fmt.Errorf("duplicate key %v in keys slice at %d and %d", hashKey(k), i, j)
			}
		}
		if _, alive := t.getKeyValue(k); !alive {
			dead++
		}
	}
	if dead != t.deadKeys {
		return fmt.Errorf("deadKeys = %d, but keys slice holds %d tombstones", t.deadKeys, dead)
	}
	if x := t.keyTracking(); x != nil {
		if n := len(x.str) + len(x.ints) + len(x.other); n != len(t.keys)-keyless {
			return fmt.Errorf("key index holds %d slots, but keys slice holds %d keys", n, len(t.keys)-keyless)
		}
		for i, k := range t.keys {
			if k.typ == typeNil {
				continue
			}
			slot, ok := x.lookup(k)
			if !ok {
				return fmt.Errorf("key index has no slot for %v (at %d)", hashKey(k), i)
			}
			if slot != i {
				return fmt.Errorf("key index puts %v at slot %d, keys slice has it at %d", hashKey(k), slot, i)
			}
		}
		if x.freeValid {
			free := map[int32]bool{}
			for _, slot := range x.free {
				free[slot] = true
			}
			for i, k := range t.keys {
				if _, alive := t.getKeyValue(k); !alive && !free[int32(i)] {
					return fmt.Errorf("tombstone %v at slot %d is missing from the free list", hashKey(k), i)
				}
			}
		}
	}
	lf := int(atomic.LoadInt32(&t.liveFrom))
	if lf > len(t.keys) {
		return fmt.Errorf("liveFrom = %d, past the %d-slot keys slice", lf, len(t.keys))
	}
	for i, k := range t.keys[:lf] {
		if _, alive := t.getKeyValue(k); alive {
			return fmt.Errorf("key %v at slot %d is live, below liveFrom = %d", hashKey(k), i, lf)
		}
	}
	for i, k := range t.keys {
		if k.typ != typeInt {
			continue
		}
		if n := k.ival(); n >= 1 && int(n) <= len(t.array) {
			if _, alive := t.getKeyValue(k); alive {
				return fmt.Errorf("key %d is live in the hash part at slot %d, but the array part covers it", n, i)
			}
		}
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
					// A key already resident in the hash part stays there and
					// keeps its ordered-keys slot (invariant (3)).
					if t.updateHashResidentInt(i, value) {
						return nil
					}
					if n := len(t.array); n >= sparseArrayMin && n == cap(t.array) && t.demoteSparseArray() {
						t.setIntHash(i, value)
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
		// A key already resident in the hash part stays there and keeps its
		// ordered-keys slot (invariant (3)).
		if t.updateHashResidentInt(int64(i), value) {
			return
		}
		if n := len(t.array); n >= sparseArrayMin && n == cap(t.array) && t.demoteSparseArray() {
			t.setIntHash(int64(i), value)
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

// shrinkArray removes trailing nils from the array part. Every caller follows
// it with releaseArrayIndices; the two are separate so that both stay small
// enough to inline into the nil-store paths of Set and SetInt, which popping
// a stack runs once per element.
func (t *Table) shrinkArray() {
	for len(t.array) > 0 && t.array[len(t.array)-1].IsNil() {
		t.array = t.array[:len(t.array)-1]
	}
}

// releaseArrayIndices finishes a shrinkArray that cut the array part down from
// old elements, forgetting the hash history of the indices it released.
func (t *Table) releaseArrayIndices(old int) {
	if t.intTombs && len(t.array) < old {
		t.orphanIndexTombstones(len(t.array), old)
	}
}

// orphanIndexTombstones strips the key from every ordered-keys tombstone for
// an index in (lo, hi], which the array part has just stopped covering.
//
// While the array covered such an index, its tombstone was stale: the entry
// predates the array growing over the index (a hash key deleted earlier, or a
// slot a promotion left behind), and invariant (3) kept it from ever being
// live. A traversal that visited the index visited it in the array part. Once
// the array shrinks below it, though, next() reads the index as a hash key
// and would resume after the stale tombstone, skipping every live key in
// front of it. Reference Lua never shrinks its array part on a store, so it
// has no such ambiguity; this restores the one answer next() should give —
// the index was an array position, and the hash part comes next in full.
//
// The slot itself stays a tombstone, so deadKeys and the free list are
// unchanged and a traversal parked on any other key keeps its position; it
// just no longer answers to the index, exactly as if the key had never had a
// hash entry. reuseOrAppendKey hands it to the next new key.
//
// Only a table whose t.keys has held a tombstone for a positive integer key
// gets here (intTombs, set where such a tombstone is made and never cleared
// while t.keys is non-empty), so the pop of an ordinary stack, with or
// without other deleted keys, pays one flag test.
func (t *Table) orphanIndexTombstones(lo, hi int) {
	if t.deadKeys == 0 {
		return
	}
	x := t.keyTracking()
	if x == nil && len(t.keys) > deadIndexThreshold && hi-lo < len(t.keys) {
		// One lookup per released index beats a scan per shrink once the
		// keys slice is long: popping a stack one element at a time would
		// otherwise scan t.keys for every pop.
		x = t.buildKeyIndex()
	}
	if x == nil || hi-lo >= len(t.keys) {
		for i, k := range t.keys {
			if k.typ == typeInt && k.ival() > int64(lo) && k.ival() <= int64(hi) {
				t.orphanSlot(x, i, k)
			}
		}
		return
	}
	for j := int64(lo) + 1; j <= int64(hi); j++ {
		if slot, ok := x.ints[j]; ok && int(slot) < len(t.keys) {
			if k := t.keys[slot]; k.typ == typeInt && k.ival() == j {
				t.orphanSlot(x, int(slot), k)
			}
		}
	}
}

// orphanSlot turns the tombstone at slot i, held by key k, into a keyless one:
// Nil never equals a key next() is handed and never reads as live.
func (t *Table) orphanSlot(x *keyIndex, i int, k Value) {
	t.keys[i] = Nil
	if x != nil {
		x.remove(k)
	}
}

// rehashToArray moves sequential integer keys from hash to array.
func (t *Table) rehashToArray() {
	moved := false
	for {
		// Respect the array-size cap. Promotion from the hash part must not
		// grow the array beyond maxTableEntries: leftover sequential keys stay
		// in the hash part (still reachable via the integer-hash get path),
		// preserving the len(t.array) <= maxTableEntries invariant that the
		// Set/SetInt append paths rely on to stay below Go's fatal-OOM ceiling.
		if len(t.array) >= maxTableEntries {
			return
		}
		nextIdx := int64(len(t.array) + 1)
		nextIdxKey := Value{typ: typeInt, n: uint64(nextIdx)}
		// Check integer hash first (most common case)
		if t.intHash != nil {
			if v, ok := t.intHash[nextIdx]; ok && !v.IsNil() {
				t.array = append(t.array, v)
				delete(t.intHash, nextIdx)
				t.removeLiveKey(nextIdxKey)
				moved = true
				continue
			}
		}
		// Fall back to general hash (for legacy or float-that-is-integer keys)
		if t.hash != nil {
			if v, ok := t.hash[nextIdx]; ok && !v.IsNil() {
				t.array = append(t.array, v)
				delete(t.hash, nextIdx)
				t.removeLiveKey(nextIdxKey)
				moved = true
				continue
			}
		}
		break
	}
	if moved {
		t.dropAllDeadKeys()
	}
}

// dropAllDeadKeys empties the ordered-keys slice when a promotion has just
// left every slot in it a tombstone. Promotion tombstones a slot rather than
// splicing it out, which is what keeps the drain linear and the slot index
// intact; a fill that interleaves hash-resident and array-resident indices
// (t[2], t[4], ... then t[1], t[3], ...) ends with a tombstone per promoted
// key and nothing else, and those would then be scanned by every later
// traversal on its way from the array part to an empty hash part.
//
// Only a promotion may call this, and only when nothing live is left: a
// traversal parked on a hash key keeps that key live, so it cannot lose its
// position here, and one parked on an array index finds the hash part empty
// either way. Deleting keys never reaches it, so an ordinary
// delete-everything leaves its tombstones exactly where next() expects them.
func (t *Table) dropAllDeadKeys() {
	if t.deadKeys == 0 || t.deadKeys != len(t.keys) {
		return
	}
	clear(t.keys) // release the boxed keys the empty slice would still pin
	t.keys = t.keys[:0]
	t.deadKeys = 0
	t.dropKeyIndex()
	// The window and the cursor hint both describe slots of the slice that
	// has just gone away. Neither can mislead a step — an empty slice bounds
	// every window at zero and answers no cursor probe — but leaving them
	// standing would have the next traversal open its window against a shape
	// recorded for a slice that no longer exists.
	atomic.StoreInt32(&t.iterBound, 0)
	atomic.StoreInt32(&t.iterShape, 0)
	atomic.StoreInt32(&t.iterCur, 0)
	atomic.StoreInt32(&t.liveFrom, 0)
	t.intTombs = false
}

// Len returns the length of the table (# operator).
// It returns a "border": an index n where t[n] is non-nil and t[n+1] is nil,
// or 0 when t[1] is nil. This follows Lua 5.5's luaH_getn algorithm: probe
// near asize/2 (the synthetic hint Lua sets at array allocation time), walk
// up to 4 entries forward or backward to find a border, otherwise binary
// search. If the array part is fully populated, probe the hash part with
// a doubling search.
func (t *Table) Len() int {
	if ws := t.weakBackend(); ws != nil {
		return ws.length()
	}
	asize := len(t.array)
	if asize > 0 {
		const maxVicinity = 4
		// Lua 5.5 sets the initial lenhint to asize/2 when the array part
		// is allocated. golua does not persist a per-table hint, so we
		// recompute it here. limit must be at least 1 (a valid 1-based
		// index in the array part).
		limit := asize / 2
		if limit < 1 {
			limit = 1
		}
		if t.array[limit-1].IsNil() {
			// t[limit] empty: there must be a border before 'limit'.
			// Walk backward up to maxVicinity entries.
			for i := 0; i < maxVicinity && limit > 1; i++ {
				limit--
				if !t.array[limit-1].IsNil() {
					return limit // 'limit' is a border
				}
			}
			// Still empty; binary search [0, limit) for the border.
			lo, hi := 0, limit
			for hi-lo > 1 {
				mid := (lo + hi) / 2
				if t.array[mid-1].IsNil() {
					hi = mid
				} else {
					lo = mid
				}
			}
			return lo
		}
		// t[limit] is present; walk forward looking for a border.
		for i := 0; i < maxVicinity && limit < asize; i++ {
			limit++
			if t.array[limit-1].IsNil() {
				return limit - 1 // 'limit - 1' is a border
			}
		}
		if t.array[asize-1].IsNil() {
			// Last element of array is empty; binary search [limit, asize).
			lo, hi := limit, asize
			for hi-lo > 1 {
				mid := (lo + hi) / 2
				if t.array[mid-1].IsNil() {
					hi = mid
				} else {
					lo = mid
				}
			}
			return lo
		}
		// Array part is fully populated up to asize; check hash part below.
	}

	// No array part or t[asize] is non-empty; check hash part.
	if t.GetInt(asize + 1).IsNil() {
		return asize
	}
	// t[asize+1] non-empty: doubling probe + binary search in hash.
	return hashSearchBorder(t, asize)
}

// hashSearchBorder finds a border in the hash part starting from a known
// present index 'i'. Mirrors Lua 5.5's hash_search but skips the random
// seed (golua does not have luaH_getn's hint state).
func hashSearchBorder(t *Table, asize int) int {
	const maxInt = int(^uint(0) >> 1)
	i := asize + 1 // caller ensures t[i] is present
	j := i + 1
	for !t.GetInt(j).IsNil() {
		i = j
		if j > maxInt/2 {
			j = maxInt
			if t.GetInt(j).IsNil() {
				break
			}
			return j // weird case: maxInt is a boundary
		}
		j *= 2
	}
	// i present, j absent; binary search in (i, j].
	for j-i > 1 {
		mid := (i + j) / 2
		if t.GetInt(mid).IsNil() {
			j = mid
		} else {
			i = mid
		}
	}
	return i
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
	t.dropKeyIndex()
	atomic.StoreInt32(&t.liveFrom, 0)
	t.intTombs = false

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
//
// Where a traversal resumes is decided entirely by the key handed back to it,
// the way reference Lua's luaH_next recovers the position by re-hashing the
// key: an index the array part covers resumes in the array part, and every
// other key resumes at its ordered-keys slot, found by keySlot. No traversal
// owns any state on the table, so any number of them — nested, interleaved,
// abandoned, or in different goroutines — can be in flight over one table at
// once without taking a key from each other or failing to finish.
//
// Two things are written to the table, both atomically so that concurrent
// traversals of a shared table do not race, and neither of which can make a
// traversal skip a key:
//
//   - the cursor hint (publishCursor), once per step. It is never trusted
//     without first finding the caller's key in the slot it names, so the
//     worst a stale or stolen hint costs is a slower step.
//   - the traversal window (setIterBound), at most twice per traversal and
//     never per step. A fresh traversal opens its own window over the whole
//     keys slice, and a window is honoured only for a key that sits inside it,
//     so one left behind by an abandoned traversal can neither truncate nor
//     reject a walk that starts after it.
func (t *Table) Next(key Value) (Value, Value, error) {
	if ws := t.weakBackend(); ws != nil {
		return ws.next(key)
	}
	if key.IsNil() {
		// Start of a traversal: record the ordered-keys length so that keys
		// appended while it is in flight do not extend it indefinitely.
		n := len(t.keys)
		// Start iteration: find first non-nil array entry
		if kv, vv, ok := t.nextArrayEntry(0); ok {
			t.setIterBound(n)
			return kv, vv, nil
		}
		// First live hash entry
		if kv, vv, ok := t.firstLiveHashEntry(n); ok {
			t.setIterBound(n)
			return kv, vv, nil
		}
		t.finishTraversal()
		return Nil, Nil, nil
	}

	// Find current key and return next.
	// Only match array-part keys if the key is exactly an integer (not a
	// float that happens to represent an integer).  Lua 5.4's next() does
	// NOT coerce float keys — next(t, 1.0) errors even when t[1] exists.
	if key.IsInt() {
		i := key.AsInt()
		if i >= 1 && int(i) <= len(t.array) {
			// Currently in array part — find next non-nil entry
			if kv, vv, ok := t.nextArrayEntry(int(i)); ok {
				return kv, vv, nil
			}
			// The array part is exhausted, so the hash part begins, at its
			// first slot. Invariant (3) is what makes that unconditional: an
			// ordered-keys entry for an index the array covers is never live,
			// so it is never a key a traversal was handed, and there is no
			// hash position to carry over from.
			if kv, vv, ok := t.firstLiveHashEntry(t.iterWindow()); ok {
				return kv, vv, nil
			}
			// No more entries.
			t.finishTraversal()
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
		if i >= 1 && int(i) <= cap(t.array) {
			if kv, vv, ok := t.nextHashAfter(key); ok {
				return kv, vv, nil
			}
			if kv, vv, ok := t.firstLiveHashEntry(t.iterWindow()); ok {
				return kv, vv, nil
			}
			t.finishTraversal()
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

// publishCursor records the slot next() has just reached. It is a hint and
// nothing else: keySlot believes it only after finding the key it was asked
// about in it, so a hint overwritten by another traversal, or left over from
// one abandoned long ago, costs at most an index probe or a scan. The store is
// atomic so that several goroutines may walk one shared table without racing,
// and it is the one thing a traversal writes per step — the slot index is what
// keeps the step O(1) for every walker that does not own the hint.
func (t *Table) publishCursor(slot int) {
	if slot < math.MaxInt32 {
		atomic.StoreInt32(&t.iterCur, int32(slot+1))
	}
}

// setIterBound publishes the ordered-keys window a fresh traversal may see, or
// 0 once a traversal has run out of entries. It is written at most twice per
// traversal — never per step — and atomically, so concurrent read-only
// traversals of one shared table neither race nor disturb each other: with the
// table unmodified every writer stores the same length, and 0 ("no window")
// describes exactly the same slots as that length.
func (t *Table) setIterBound(n int) {
	if n > math.MaxInt32 {
		n = 0 // no window at all, rather than a truncated one
	}
	if int(atomic.LoadInt32(&t.iterBound)) != n {
		atomic.StoreInt32(&t.iterBound, int32(n))
	}
	if shape := t.keysShape(); int(atomic.LoadInt32(&t.iterShape)) != shape {
		atomic.StoreInt32(&t.iterShape, int32(shape))
	}
}

// keysShape summarises the ordered-keys slice in one number: it changes on
// every append, every delete that leaves a tombstone, and every insert that
// takes a tombstone's slot over. Equality with the value recorded when a
// window was opened is what finishTraversal reads as "nothing has moved under
// anyone's feet since". Clamped so a slice longer than an int32 simply never
// compares equal, which errs towards keeping the window.
func (t *Table) keysShape() int {
	n := len(t.keys) + t.deadKeys
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return n
}

// finishTraversal drops the window of a traversal that has just run out of
// entries, so that a later probe of the same table is not truncated by a
// window it never opened.
//
// It gives the window up only when the ordered-keys slice is exactly as it was
// when the window opened — same length, same tombstone count — so nothing was
// appended, deleted, or slotted into a tombstone while the traversal ran. Both
// halves matter: an insert that takes over a tombstone's slot leaves the
// length unchanged while still handing a walk a key it has not seen.
//
// Otherwise the window stays. Traversals share one window per table — that is
// what makes it cost two stores per traversal rather than state per walk — so
// the traversal that finishes first must not un-fence the ones still walking.
// Dropping it there is exactly how two interleaved next() walks that each
// insert as they go become walks with no upper bound at all, chasing their own
// insertions forever.
//
// A window left standing costs a later bare next(t, k) — one with no fresh
// next(t, nil) before it — the keys the slice grew by while the abandoned
// traversal was in flight: the chain stops at the old window rather than at
// the end of the slice, which on a table that doubled mid-traversal can be
// most of it. Growing a table while a traversal over it is abandoned and then
// resuming a bare chain into the growth is unspecified in the manual, and the
// alternative — believing every bare chain over a table that has grown — is
// what lets a walk chase its own insertions. The next full traversal reopens
// the window over the whole slice, so a pairs() loop never sees this.
func (t *Table) finishTraversal() {
	if int(atomic.LoadInt32(&t.iterBound)) != len(t.keys) {
		return
	}
	if int(atomic.LoadInt32(&t.iterShape)) != t.keysShape() {
		return
	}
	t.setIterBound(0)
}

// iterWindow returns the highest ordered-keys slot the current step may look
// at.
//
// A traversal is confined to the keys that existed when it started, which is
// what keeps
//
//	for k in pairs(t) do t[k .. "x"] = 1 end
//
// terminating instead of chasing its own insertions; reference Lua bounds the
// same loop with its fixed-size node array. A traversal that stops early — a
// break, or the next(t) == nil emptiness probe — leaves its window behind, and
// a bare next(t, k) with no fresh start still sees it, which is how a resumed
// walk stays confined to what its own traversal began with. Any walk that
// starts with next(t, nil) replaces it, so a leftover cannot truncate a walk
// that started after it.
//
// A step whose key sits at or past the window is confined to the window all the
// same. Such a step is walking outside what the window describes: the key was
// created after the window opened, or the key the walk is parked on was deleted
// and created again while something else took over the slot it left, which
// moves it to the end of the slice. Widening the window for that step, or
// leaving the step unfenced, both let a walk be refenced one slot higher every
// time its own body appends, which is a walk with no upper bound at all.
// Confining it to the window costs at most a step that stops earlier than the
// slice would allow, which is unspecified territory — the walk has already
// mutated the table it is traversing — and never lets a walk chase a slice it
// is itself extending.
func (t *Table) iterWindow() int {
	n := len(t.keys)
	if b := int(atomic.LoadInt32(&t.iterBound)); b > 0 && b < n {
		return b
	}
	return n
}

// firstLiveHashEntry returns the first live (non-dead) hash entry below bound,
// skipping tombstones left by deletions during iteration.
//
// The scan starts at liveFrom, a slot below which every ordered-keys entry is
// known to be a tombstone, and records where it found the first live entry.
// Without it the clear-by-next idiom
//
//	local k = next(t)
//	while k ~= nil do t[k] = nil; k = next(t) end
//
// rescanned the growing run of tombstones at the front of t.keys on every
// call, which is quadratic in the table's size. With it each tombstone is
// stepped over once, however many traversals start after it.
//
// liveFrom only ever has to be a lower bound, and never past len(t.keys).
// Deleting a key cannot falsify it, and the paths that bring a slot back to
// life lower it (slotRevived). Appending cannot either: the new slot is at
// len(t.keys), at or above the bound. Dropping the tail slot (removeLiveKey)
// drops a live key, which the bound already sits at or below, and the paths
// that renumber or empty t.keys reset it. So appendKey, the insert path,
// never touches it. A traversal writes it, atomically like the cursor hint:
// concurrent traversals of an unmodified shared table all derive it from the
// same slice, so whichever store lands last is still a true bound.
func (t *Table) firstLiveHashEntry(bound int) (Value, Value, bool) {
	if bound > len(t.keys) {
		bound = len(t.keys)
	}
	from := int(atomic.LoadInt32(&t.liveFrom))
	i := from
	for ; i < bound; i++ {
		k := t.keys[i]
		if v, alive := t.getKeyValue(k); alive {
			t.advanceLiveFrom(from, i)
			t.publishCursor(i)
			return k, v, true
		}
	}
	t.advanceLiveFrom(from, i)
	return Nil, Nil, false
}

// advanceLiveFrom records that the slots in [from, i) were all found dead,
// where from is the liveFrom value the scan started at.
func (t *Table) advanceLiveFrom(from, i int) {
	if i > from && i <= math.MaxInt32 {
		atomic.StoreInt32(&t.liveFrom, int32(i))
	}
}

// nextHashAfter returns the next live hash entry after key k.
// If k exists and has no following live entries, returns (Nil, Nil, true).
// If k has no ordered-keys slot at all, returns ok=false.
//
// This is the only place that asks for a slot index to be built, and only
// through slotForTraversal, which builds one just when the cursor hint stops
// answering. An index exists because more than one traversal was walking the
// table, never because it was filled, and a keys slice short enough to scan
// never gets one at all.
//
// Soundness rests on ordered-keys invariant (1) (see the Table doc comment):
// t.keys never holds a key twice, so the slot keySlot reports really is k's
// slot — there cannot be another slot holding an equal key whose successor
// would differ. Anything that reintroduces duplicate keys silently breaks this
// as well as pairs() termination.
func (t *Table) nextHashAfter(k Value) (Value, Value, bool) {
	slot, ok := t.slotForTraversal(k)
	if !ok {
		return Nil, Nil, false
	}
	return t.hashEntryAfterIdx(slot, t.iterWindow())
}

// hashEntryAfterIdx returns the first live hash entry after position i in
// t.keys. If no live entry follows, the hash traversal is complete: its window
// is dropped and (Nil, Nil, true) is returned.
func (t *Table) hashEntryAfterIdx(i, bound int) (Value, Value, bool) {
	if bound > len(t.keys) {
		bound = len(t.keys)
	}
	for j := i + 1; j < bound; j++ {
		nextK := t.keys[j]
		if v, alive := t.getKeyValue(nextK); alive {
			t.publishCursor(j)
			return nextK, v, true
		}
	}
	t.finishTraversal()
	return Nil, Nil, true
}

// ForEach calls fn for each key-value pair in the table.
func (t *Table) ForEach(fn func(key, value Value) bool) {
	if ws := t.weakBackend(); ws != nil {
		ws.forEach(fn)
		return
	}
	// The callback may insert, which can move indices between the array and the
	// hash part (demoteSparseArray) or reallocate the array. So look every index
	// up where it lives by now, and leave what the array part covered at the
	// start out of the second loop: those indices have had their turn. The
	// bound is fixed because a callback that appends must not extend the walk.
	covered := len(t.array)
	for i := 0; i < covered; i++ {
		var v Value
		if i < len(t.array) {
			v = t.array[i]
		} else {
			v = t.GetInt(i + 1)
		}
		if !v.IsNil() {
			if !fn(NewInt(int64(i+1)), v) {
				return
			}
		}
	}
	// Index rather than range: the callback may insert, which can reallocate
	// t.keys and zero the abandoned backing array. A ranged loop captures the
	// old slice header and would then read wiped entries, silently skipping
	// every key after the insert.
	for i := 0; i < len(t.keys); i++ {
		k := t.keys[i]
		if k.typ == typeInt && k.ival() >= 1 && k.ival() <= int64(covered) {
			continue
		}
		if v, alive := t.getKeyValue(k); alive {
			if !fn(k, v) {
				return
			}
		}
	}
}
