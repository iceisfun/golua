package stdlib

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/iceisfun/golua/v2/vm"
)

// stringLibrary is the contents of the string table.
var stringLibrary = library{
	{"len", vm.NewNativeFunc(stringLen)},
	{"sub", vm.NewNativeFunc(stringSub)},
	{"upper", vm.NewNativeFunc(stringUpper)},
	{"lower", vm.NewNativeFunc(stringLower)},
	{"rep", vm.NewNativeFunc(stringRep)},
	{"reverse", vm.NewNativeFunc(stringReverse)},
	{"byte", vm.NewNativeFunc(stringByte)},
	{"char", vm.NewNativeFunc(stringChar)},
	{"find", vm.NewNativeFunc(stringFind)},
	{"format", vm.NewNativeFunc(stringFormat)},
	{"gsub", vm.NewNativeFunc(stringGsub)},
	{"match", vm.NewNativeFunc(stringMatch)},
	{"gmatch", vm.NewNativeFunc(stringGmatch)},
	{"dump", vm.NewNativeFunc(stringDump)},
	{"pack", vm.NewNativeFunc(stringPack)},
	{"unpack", vm.NewNativeFunc(stringUnpack)},
	{"packsize", vm.NewNativeFunc(stringPacksize)},
}

// stringArithLibrary holds the arithmetic metamethods of strings, which coerce
// to number. If a script sets one to nil, coercion stops for that operator, as
// in Lua 5.4.
var stringArithLibrary = library{
	{vm.MetaAdd, vm.NewNativeFunc(makeStringArith("add", func(a, b float64) float64 { return a + b }, func(a, b int64) int64 { return a + b }))},
	{vm.MetaSub, vm.NewNativeFunc(makeStringArith("sub", func(a, b float64) float64 { return a - b }, func(a, b int64) int64 { return a - b }))},
	{vm.MetaMul, vm.NewNativeFunc(makeStringArith("mul", func(a, b float64) float64 { return a * b }, func(a, b int64) int64 { return a * b }))},
	{vm.MetaDiv, vm.NewNativeFunc(makeStringArith("div", func(a, b float64) float64 { return a / b }, nil))},
	{vm.MetaIDiv, vm.NewNativeFunc(makeStringArithFloorDiv())},
	{vm.MetaMod, vm.NewNativeFunc(makeStringArithMod())},
	{vm.MetaPow, vm.NewNativeFunc(makeStringArith("pow", func(a, b float64) float64 { return vm.PowWithSubnormalFix(a, b) }, nil))},
	{vm.MetaUnm, vm.NewNativeFunc(stringMetaUnm)},
}

func openString(v *vm.VM) {
	strLib := vm.NewTable(newLibraryTable(stringLibrary, 0))
	v.SetGlobal("string", strLib)

	// Create a separate string metatable (distinct from the string library).
	// Lua 5.4: getmetatable("") ~= string (they are different tables).
	// The metatable has __index pointing to the string library and default
	// arithmetic metamethods that perform string-to-number coercion.
	strMeta := vm.NewTableWithSize(0, 1+len(stringArithLibrary))
	strMeta.SetString(vm.MetaIndex, strLib)
	stringArithLibrary.addTo(strMeta)
	v.SetStringMeta(strMeta)
}

// string.len(s)
func stringLen(v *vm.VM) int {
	s := getString(v, 1, "string.len")
	v.Set(0, vm.NewInt(int64(len(s))))
	return 1
}

// string.sub(s, i [, j])
func stringSub(v *vm.VM) int {
	s := getString(v, 1, "string.sub")
	i := getInt(v, 2, "string.sub")
	j := int64(len(s))
	if !v.Get(3).IsNil() {
		j = getInt(v, 3, "string.sub")
	}

	// Lua uses 1-based indexing, negative indices count from end
	start := posRelat(i, len(s))
	end := posRelat(j, len(s))

	if start < 1 {
		start = 1
	}
	if end > len(s) {
		end = len(s)
	}
	if start > end {
		v.Set(0, vm.NewString(""))
		return 1
	}

	v.Set(0, vm.NewString(s[start-1:end]))
	return 1
}

// string.upper(s) — ASCII-only, byte-level (Lua strings are byte sequences)
func stringUpper(v *vm.VM) int {
	s := getString(v, 1, "string.upper")
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 32
		}
	}
	v.Set(0, vm.NewString(string(b)))
	return 1
}

// string.lower(s) — ASCII-only, byte-level (Lua strings are byte sequences)
func stringLower(v *vm.VM) int {
	s := getString(v, 1, "string.lower")
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	v.Set(0, vm.NewString(string(b)))
	return 1
}

// string.rep(s, n [, sep])
func stringRep(v *vm.VM) int {
	s := getString(v, 1, "string.rep")
	n := getInt(v, 2, "string.rep")
	sep := ""
	if !v.Get(3).IsNil() {
		sep = getString(v, 3, "string.rep")
	}

	// An empty result needs no work, however large n is (reference str_rep
	// returns "" when l + lsep == 0 before looking at n).
	if n <= 0 || len(s)+len(sep) == 0 {
		v.Set(0, vm.NewString(""))
		return 1
	}

	// total = len(s)*n + len(sep)*(n-1). Reference Lua distinguishes two
	// failure modes here:
	//   - "resulting string too large" when this size computation overflows
	//     the maximum representable size (LUA_MAXINTEGER).
	//   - "not enough memory" when the size is representable but the
	//     allocation cannot be satisfied.
	// We mirror that distinction. We also keep a sandbox cap well below Go's
	// allocation ceiling to avoid unrecoverable runtime OOM panics that bypass
	// pcall/recover; sizes above the cap (but representable) report the same
	// "not enough memory" reference would give for an unsatisfiable allocation.
	const maxSize int64 = 1<<30 - 1 // ~1GB, must reject before Go allocator fails
	sLen := int64(len(s))
	sepLen := int64(len(sep))
	unit := sLen + sepLen // bytes contributed per repetition (sep counted n times)
	// Reference Lua's overflow guard: l + lsep > MAXSIZE / n. When this holds
	// the size computation would overflow the maximum representable size, so
	// report "resulting string too large". (math.MaxInt64 stands in for
	// LUA_MAXINTEGER / MAXSIZE.)
	if unit > 0 && unit > math.MaxInt64/n {
		panic("resulting string too large")
	}
	totalSize := sLen*n + sepLen*(n-1)
	// Reference Lua's buffer allocator rejects a request of >= MAX_SIZE
	// (LUA_MAXINTEGER on 64-bit) with "resulting string too large" before any
	// allocation is attempted (lauxlib.c:newbuffsize, sz >= MAX_SIZE - B->n).
	// This fires even when the size is representable, so it must be checked
	// before the "not enough memory" allocation-failure path below. Example:
	// string.rep("x", math.maxinteger) has totalSize == MaxInt64 and the guard
	// above does not catch it (unit==1, MaxInt64/n==1, 1 > 1 is false).
	if totalSize >= math.MaxInt64 {
		panic("resulting string too large")
	}
	// The size is representable but may exceed the sandbox cap (or be
	// unallocatable in reference Lua); mirror reference's "not enough memory".
	// Raise it as a bare LuaError (no file:line: prefix) because reference Lua
	// never applies luaL_where to a memory error (LUA_ERRMEM is bare).
	if totalSize > maxSize {
		panic(&vm.LuaError{Value: vm.NewString("not enough memory")})
	}

	var result strings.Builder
	result.Grow(int(totalSize))
	for i := int64(0); i < n; i++ {
		if i > 0 {
			result.WriteString(sep)
		}
		result.WriteString(s)
	}
	v.Set(0, vm.NewString(result.String()))
	return 1
}

// string.reverse(s)
func stringReverse(v *vm.VM) int {
	s := getString(v, 1, "string.reverse")
	b := []byte(s)
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	v.Set(0, vm.NewString(string(b)))
	return 1
}

// string.byte(s [, i [, j]])
func stringByte(v *vm.VM) int {
	s := getString(v, 1, "string.byte")
	i := int64(1)
	if !v.Get(2).IsNil() {
		i = getInt(v, 2, "string.byte")
	}
	j := i
	if !v.Get(3).IsNil() {
		j = getInt(v, 3, "string.byte")
	}

	start := posRelat(i, len(s))
	end := posRelat(j, len(s))

	if start < 1 {
		start = 1
	}
	if end > len(s) {
		end = len(s)
	}

	// After clamping, an empty/inverted range yields no results. Returning
	// here also avoids int overflow in the n computation below when the
	// raw indices are extreme (e.g. j = math.mininteger).
	if start > end {
		return 0
	}

	n := end - start + 1
	if n > 0 {
		v.EnsureStack(v.Base() + n)
	}
	count := 0
	for idx := start; idx <= end; idx++ {
		v.Set(count, vm.NewInt(int64(s[idx-1])))
		count++
	}
	return count
}

// string.char(...)
func stringChar(v *vm.VM) int {
	n := v.ArgCount()
	var buf bytes.Buffer
	for i := 1; i <= n; i++ {
		c := getInt(v, i, "string.char")
		if c < 0 || c > 255 {
			callerArgError(v, i, "string.char", "value out of range")
		}
		buf.WriteByte(byte(c))
	}
	v.Set(0, vm.NewString(buf.String()))
	return 1
}

// hasPatternSpecials returns true if the pattern contains any Lua pattern
// special characters. Matches Lua 5.4's SPECIALS = "^$*+?.([%-".
// Note: ')' and ']' are intentionally NOT in this set.
func hasPatternSpecials(pattern string) bool {
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '^', '$', '*', '+', '?', '.', '(', '[', '%', '-':
			return true
		}
	}
	return false
}

// string.find(s, pattern [, init [, plain]])
func stringFind(v *vm.VM) int {
	s := getString(v, 1, "string.find")
	pattern := getString(v, 2, "string.find")
	init := int64(1)
	if !v.Get(3).IsNil() {
		init = getInt(v, 3, "string.find")
	}
	plain := false
	if !v.Get(4).IsNil() {
		plain = v.Get(4).ToBool()
	}

	start := posRelat(init, len(s))
	if start < 1 {
		start = 1
	}
	if start > len(s)+1 {
		v.Set(0, vm.Nil)
		return 1
	}

	// Lua 5.4 optimization: if pattern contains no special characters,
	// use plain substring search. The specials set matches Lua 5.4's
	// SPECIALS string "^$*+?.([%-" — note that ')' and ']' are NOT
	// considered specials, so patterns like "a)b" do a plain search.
	if !plain && !hasPatternSpecials(pattern) {
		plain = true
	}

	if plain {
		searchStr := s[start-1:]
		idx := strings.Index(searchStr, pattern)
		if idx == -1 {
			v.Set(0, vm.Nil)
			return 1
		}
		v.Set(0, vm.NewInt(int64(start+idx)))
		v.Set(1, vm.NewInt(int64(start+idx+len(pattern)-1)))
		return 2
	}

	// Pattern matching
	mStart, mEnd, caps, found := luaMatchFrom(s, pattern, int(init))
	if !found {
		v.Set(0, vm.Nil)
		return 1
	}
	checkCaptures(caps)

	v.Set(0, vm.NewInt(int64(mStart+1))) // 1-based
	v.Set(1, vm.NewInt(int64(mEnd)))     // inclusive end
	nret := 2

	for i, c := range caps {
		if c.isPos {
			v.Set(2+i, vm.NewInt(int64(c.pos)))
		} else {
			v.Set(2+i, vm.NewString(c.str))
		}
	}
	return nret + len(caps)
}

// maxStrResultSize bounds strings built incrementally by string library
// functions (gsub, format), matching the cap string.rep/concat use. It must
// reject before the result reaches a size Go's allocator fatally OOMs on (which
// recover()/pcall cannot catch), keeping an adversarial input a catchable Lua
// error instead of a host-process abort.
const maxStrResultSize = 1<<30 - 1

// capBuilder accumulates a string result under a byte limit that is enforced
// BEFORE every write. Testing the size after building is useless: the oversized
// allocation is itself the failure, because a Go runtime OOM is a fatal error no
// pcall/recover can catch. The limit is normally maxStrResultSize; a nested
// builder (gsub's replacement expansion) gets only the budget the enclosing
// result has left, so no intermediate can outgrow the final cap either.
//
// Like table.concat it keeps the pieces and joins them once at the end instead
// of copying everything into one growing buffer. That matters for the rejection
// path: "%s%s%s..." over a 100MB argument is refused having allocated nothing
// beyond the argument itself, where a growing buffer would first have to reach
// the limit — a gigabyte of copying — to discover the result is too big.
type capBuilder struct {
	pending strings.Builder // small pieces, copied
	parts   []string        // pieces in order, large ones held by reference
	n       int             // total bytes of parts + pending
	limit   int
}

// largePiece is the size from which a piece is held by reference rather than
// copied into pending; below it the copy is cheaper than a slice entry.
const largePiece = 4096

// reserve raises the same catchable error the other string builders use when n
// more bytes would push the result past the limit.
func (cb *capBuilder) reserve(n int) {
	if n > cb.limit-cb.n {
		panic("resulting string too large")
	}
}

// addString / addChar mirror luaL_addstring / luaL_addchar. The by-reference
// path is split out to keep the common small-piece path short.
func (cb *capBuilder) addString(s string) {
	cb.reserve(len(s))
	cb.n += len(s)
	if len(s) >= largePiece {
		cb.addRef(s)
		return
	}
	cb.pending.WriteString(s)
}

// addBytes copies a short piece, such as one formatted into a local buffer.
func (cb *capBuilder) addBytes(p []byte) {
	cb.reserve(len(p))
	cb.n += len(p)
	cb.pending.Write(p)
}

func (cb *capBuilder) addRef(s string) {
	cb.flush()
	cb.parts = append(cb.parts, s)
}

func (cb *capBuilder) addChar(c byte) {
	cb.reserve(1)
	cb.n++
	cb.pending.WriteByte(c)
}

func (cb *capBuilder) flush() {
	if cb.pending.Len() > 0 {
		cb.parts = append(cb.parts, cb.pending.String())
		cb.pending.Reset()
	}
}

func (cb *capBuilder) Len() int { return cb.n }

func (cb *capBuilder) String() string {
	if len(cb.parts) == 0 {
		return cb.pending.String()
	}
	cb.flush()
	return strings.Join(cb.parts, "")
}

// string.gsub(s, pattern, repl [, n])
func stringGsub(v *vm.VM) int {
	// C-level function: neither a replacement function nor a replacement table's
	// __index may yield across this boundary, matching reference Lua. This
	// subsumes the per-call guard inside callGsubFunc.
	defer v.EnterNonYieldable()()
	s := getString(v, 1, "string.gsub")
	pattern := getString(v, 2, "string.gsub")
	maxRepl := -1
	if v.ArgCount() >= 4 && !v.Get(4).IsNil() {
		n := int(getInt(v, 4, "string.gsub"))
		if n < 0 {
			n = 0
		}
		maxRepl = n
	}

	repl := v.Get(3)
	// Validate replacement type — Lua 5.4 also accepts numbers (coerced to string)
	if repl.IsNumber() {
		repl = vm.NewString(valueToString(repl))
	} else if !repl.IsString() && !repl.IsFunction() && !repl.IsNativeFunc() &&
		(!repl.IsTable() || repl.AsTable().IsThread()) {
		got := argTypeOrNone(v, repl, v.ArgCount() < 3)
		callerArgError(v, 3, "string.gsub", fmt.Sprintf("string/function/table expected, got %s", got))
	}
	// Handle anchor
	anchored := false
	searchPat := pattern
	if len(searchPat) > 0 && searchPat[0] == '^' {
		anchored = true
		searchPat = searchPat[1:]
	}

	// Capped like string.rep/concat (1<<30): an unbounded gsub (many matches ×
	// a large replacement) would otherwise grow the result past what Go can
	// allocate and trigger an UNCATCHABLE runtime fatal OOM that aborts the host
	// — a sandbox escape.
	result := capBuilder{limit: maxStrResultSize}
	count := 0
	changed := false // track whether any substitution modified text
	pos := 0         // 0-based current position
	lit := 0         // start of the subject text not yet copied to result
	lastMatch := -1  // 0-based end of last match, -1 = none

	ms := matchState{s: s, p: searchPat}
	first, hasFirst := patternFirstByte(searchPat)
	hasFirst = hasFirst && !anchored
	replStr, replIsStr := "", repl.IsString()
	replLiteral := false
	if replIsStr {
		replStr = repl.AsString()
		replLiteral = strings.IndexByte(replStr, '%') < 0
	}
	var capBuf [4]captureValue

	// flush copies the unmatched text preceding the match at pos.
	flush := func() {
		result.addString(s[lit:pos])
		lit = pos
	}

	for pos <= len(s) && (maxRepl < 0 || count < maxRepl) {
		if hasFirst {
			pos = nextStart(s, pos, first)
		}
		end := ms.matchAt(pos)
		if end != -1 && end != lastMatch {
			// Valid match at [pos, end)
			if replLiteral {
				if replStr != s[pos:end] {
					flush()
					result.addString(replStr)
					changed = true
					lit = end
				}
			} else if replIsStr {
				// For string replacements, unfinished captures are only
				// an error if %N actually references them.
				caps := ms.appendCaptures(capBuf[:0])
				flush()
				if expandReplacement(&result, replStr, s[pos:end], caps) {
					changed = true
				}
				lit = end
			} else {
				// Build capture list (default to whole match if no explicit captures)
				caps := ms.appendCaptures(capBuf[:0])
				if len(caps) == 0 {
					caps = append(caps, captureValue{str: s[pos:end]})
				}

				var replacement string
				substituted := false // true if repl function/table produced a value
				if repl.IsFunction() || repl.IsNativeFunc() {
					checkCaptures(caps)
					replacement, substituted = callGsubFunc(v, repl, caps, s[pos:end])
				} else if repl.IsTable() {
					// Table replacement keys off only the FIRST capture (Lua's
					// push_onecapture(0)), so only that capture must be finished —
					// unlike the function path, which materializes every capture.
					if caps[0].unfinished {
						panic("unfinished capture")
					}
					replacement, substituted = lookupGsubTable(v, repl, caps[0], s[pos:end])
				}
				if substituted {
					flush()
					result.addString(replacement)
					changed = true
					lit = end
				}
			}
			count++
			lastMatch = end

			if end == pos {
				// Empty match: keep the current char and advance
				pos++
			} else {
				pos = end
			}
		} else {
			// No match or duplicate empty match: keep the char and advance
			pos++
		}

		if anchored {
			break
		}
	}

	// Optimization: when no substitution changed any text, return the
	// original string object (same pointer identity, matching Lua 5.4).
	// A number subject must still come back as a string: reference
	// luaL_checklstring coerces the argument slot in place before the
	// no-change shortcut copies it.
	if !changed && v.Get(1).IsString() {
		v.Set(0, v.Get(1))
	} else if !changed {
		v.Set(0, vm.NewString(s))
	} else {
		// Append remaining text
		if lit < len(s) {
			result.addString(s[lit:])
		}
		v.Set(0, vm.NewString(result.String()))
	}
	v.Set(1, vm.NewInt(int64(count)))
	return 2
}

// expandReplacement appends the replacement string for the match whole to
// result, expanding captures, and reports whether the expansion differs from
// the text it replaces. result's limit bounds the expansion as it is built: a
// single replacement (say "%1" repeated over a huge capture) can outgrow the
// whole budget on its own.
func expandReplacement(result *capBuilder, repl, whole string, caps []captureValue) bool {
	differs := false
	off := 0 // length of the expansion so far
	add := func(piece string) {
		result.addString(piece)
		differs = differs || !strings.HasPrefix(whole[off:], piece)
		if !differs {
			off += len(piece)
		}
	}
	for i := 0; i < len(repl); {
		if repl[i] != '%' {
			n := strings.IndexByte(repl[i:], '%')
			if n < 0 {
				n = len(repl) - i
			}
			add(repl[i : i+n])
			i += n
			continue
		}
		if i+1 >= len(repl) {
			panic("invalid use of '%' in replacement string")
		}
		next := repl[i+1]
		switch {
		case next >= '0' && next <= '9':
			idx := int(next - '0')
			// Without explicit captures, %1 is the whole match.
			if idx == 0 || (idx == 1 && len(caps) == 0) {
				add(whole)
			} else if idx <= len(caps) {
				c := caps[idx-1]
				if c.unfinished {
					panic("unfinished capture")
				}
				if c.isPos {
					add(strconv.Itoa(c.pos))
				} else {
					add(c.str)
				}
			} else {
				panic(fmt.Sprintf("invalid capture index %%%c", next))
			}
		case next == '%':
			add("%")
		default:
			panic("invalid use of '%' in replacement string")
		}
		i += 2
	}
	return differs || off != len(whole)
}

// callGsubFunc calls a function for gsub replacement.
// Returns the replacement string and whether a substitution occurred
// (true when the function returned a non-nil, non-false value).
func callGsubFunc(v *vm.VM, fn vm.Value, captures []captureValue, wholeMatch string) (string, bool) {
	args := make([]vm.Value, len(captures))
	for i, cap := range captures {
		if cap.isPos {
			args[i] = vm.NewInt(int64(cap.pos))
		} else {
			args[i] = vm.NewString(cap.str)
		}
	}

	// Use ProtectedCall but re-panic on error (Lua propagates gsub function
	// errors). The non-yieldable boundary is established once at stringGsub entry.
	results, err := v.ProtectedCallNoTBCClose(fn, args)
	if err != nil {
		panic(err)
	}
	if len(results) == 0 {
		return wholeMatch, false
	}

	ret := results[0]
	if ret.IsString() {
		return ret.AsString(), true
	} else if ret.IsNumber() {
		return valueToString(ret), true
	} else if ret.IsNil() || (ret.IsBool() && !ret.AsBool()) {
		return wholeMatch, false
	}
	panic(fmt.Sprintf("invalid replacement value (a %s)", ret.Type()))
}

// lookupGsubTable looks up a gsub replacement from a table.
// Returns the replacement string and whether a substitution occurred.
func lookupGsubTable(v *vm.VM, repl vm.Value, c captureValue, wholeMatch string) (string, bool) {
	var key vm.Value
	if c.isPos {
		key = vm.NewInt(int64(c.pos))
	} else {
		key = vm.NewString(c.str)
	}
	val, err := v.TableGet(repl.AsTable(), key)
	if err != nil {
		panic(err)
	}
	if val.IsString() {
		return val.AsString(), true
	} else if val.IsNumber() {
		return valueToString(val), true
	} else if val.IsNil() || (val.IsBool() && !val.AsBool()) {
		return wholeMatch, false
	}
	panic(fmt.Sprintf("invalid replacement value (a %s)", val.Type()))
}

// string.match(s, pattern [, init])
func stringMatch(v *vm.VM) int {
	s := getString(v, 1, "string.match")
	pattern := getString(v, 2, "string.match")
	init := int64(1)
	if !v.Get(3).IsNil() {
		init = getInt(v, 3, "string.match")
	}

	mStart, mEnd, caps, found := luaMatchFrom(s, pattern, int(init))
	if !found {
		v.Set(0, vm.Nil)
		return 1
	}
	checkCaptures(caps)

	if len(caps) == 0 {
		// No explicit captures, return whole match
		v.Set(0, vm.NewString(s[mStart:mEnd]))
		return 1
	}

	// Return all captures
	for i, c := range caps {
		if c.isPos {
			v.Set(i, vm.NewInt(int64(c.pos)))
		} else {
			v.Set(i, vm.NewString(c.str))
		}
	}
	return len(caps)
}

// gmatchState is the mutable iteration state of a gmatch iterator,
// exposed as its third upvalue like reference GMatchState.
type gmatchState struct {
	pos       int // 0-based scan position
	lastMatch int // 0-based end of last match, -1 = none
}

// string.gmatch(s, pattern [, init])
func stringGmatch(v *vm.VM) int {
	s := getString(v, 1, "string.gmatch")
	pattern := getString(v, 2, "string.gmatch")
	init := 1
	if !v.Get(3).IsNil() {
		init = int(getInt(v, 3, "string.gmatch"))
	}

	// Resolve negative init
	if init < 0 {
		init = len(s) + init + 1
	}
	if init < 1 {
		init = 1
	}

	// Iterator state lives in a heap struct so the third C-closure upvalue
	// can expose it as a userdata, mirroring reference gmatch's GMatchState
	// (subject, pattern, state — visible via debug.getupvalue).
	st := &gmatchState{pos: init - 1, lastMatch: -1}

	first, hasFirst := patternFirstByte(pattern)
	iter := vm.NewNativeFuncWithNups(func(v *vm.VM) int {
		ms := matchState{s: s, p: pattern}
		for st.pos <= len(s) {
			if hasFirst {
				st.pos = nextStart(s, st.pos, first)
			}
			end := ms.matchAt(st.pos)
			if end != -1 && end != st.lastMatch {
				// Valid match
				matchStart := st.pos
				st.lastMatch = end

				// Advance for next iteration
				if end == st.pos {
					st.pos++ // empty match: move forward 1
				} else {
					st.pos = end
				}

				// Return captures or whole match
				var capBuf [4]captureValue
				if caps := ms.appendCaptures(capBuf[:0]); len(caps) > 0 {
					checkCaptures(caps)
					for i, c := range caps {
						if c.isPos {
							v.Set(i, vm.NewInt(int64(c.pos)))
						} else {
							v.Set(i, vm.NewString(c.str))
						}
					}
					return len(caps)
				}
				v.Set(0, vm.NewString(s[matchStart:end]))
				return 1
			}
			st.pos++
		}
		return 0
	}, 3)

	// Store upvalues for debug.getupvalue introspection (matches the
	// reference C closure: subject, pattern, state userdata)
	iter.SetNativeFuncUpvalue(1, vm.NewString(s))
	iter.SetNativeFuncUpvalue(2, vm.NewString(pattern))
	iter.SetNativeFuncUpvalue(3, vm.NewUserdataValue(st, nil))

	v.Set(0, iter)
	return 1
}

// makeStringArith creates a string arithmetic metamethod that coerces
// operands to numbers and performs the operation. If one operand cannot
// be coerced, it falls back to the other operand's metamethod (matching
// Lua 5.4.6+ behavior).
func makeStringArith(opName string, floatOp func(float64, float64) float64, intOp func(int64, int64) int64) func(*vm.VM) int {
	mmName := "__" + opName
	return func(v *vm.VM) int {
		a, b := v.Get(1), v.Get(2)
		cv1, ok1 := coerceToNumber(a)
		cv2, ok2 := coerceToNumber(b)
		if !ok1 || !ok2 {
			// Try the other operand's metamethod (skip strings to avoid recursion)
			if result, ok := stringArithFallback(v, a, b, ok1, ok2, mmName); ok {
				v.Set(0, result)
				return 1
			}
			panic(fmt.Sprintf("attempt to %s a '%s' with a '%s'", opName, a.Type(), b.Type()))
		}
		// Integer path (when both are int and intOp is available)
		if intOp != nil && cv1.IsInt() && cv2.IsInt() {
			v.Set(0, vm.NewInt(intOp(cv1.AsInt(), cv2.AsInt())))
			return 1
		}
		n1, _ := cv1.ToNumber()
		n2, _ := cv2.ToNumber()
		v.Set(0, vm.NewFloat(floatOp(n1, n2)))
		return 1
	}
}

func makeStringArithFloorDiv() func(*vm.VM) int {
	return func(v *vm.VM) int {
		a, b := v.Get(1), v.Get(2)
		cv1, ok1 := coerceToNumber(a)
		cv2, ok2 := coerceToNumber(b)
		if !ok1 || !ok2 {
			if result, ok := stringArithFallback(v, a, b, ok1, ok2, vm.MetaIDiv); ok {
				v.Set(0, result)
				return 1
			}
			panic(fmt.Sprintf("attempt to idiv a '%s' with a '%s'", a.Type(), b.Type()))
		}
		if cv1.IsInt() && cv2.IsInt() {
			i1, i2 := cv1.AsInt(), cv2.AsInt()
			if i2 == 0 {
				// Raised from within the string arithmetic metamethod, which in
				// reference Lua is a C frame; the error therefore carries NO
				// source position. Panicking an error value routes through the
				// VM's bare-error path (matching luaG_runerror on a C frame),
				// whereas a string panic would get a source:line: prefix from
				// luaL_where.
				panic(errors.New("attempt to divide by zero"))
			}
			if i2 == -1 {
				v.Set(0, vm.NewInt(-i1))
				return 1
			}
			q := i1 / i2
			if (i1^i2) < 0 && q*i2 != i1 {
				q--
			}
			v.Set(0, vm.NewInt(q))
			return 1
		}
		n1, _ := cv1.ToNumber()
		n2, _ := cv2.ToNumber()
		v.Set(0, vm.NewFloat(math.Floor(n1/n2)))
		return 1
	}
}

func makeStringArithMod() func(*vm.VM) int {
	return func(v *vm.VM) int {
		a, b := v.Get(1), v.Get(2)
		cv1, ok1 := coerceToNumber(a)
		cv2, ok2 := coerceToNumber(b)
		if !ok1 || !ok2 {
			if result, ok := stringArithFallback(v, a, b, ok1, ok2, vm.MetaMod); ok {
				v.Set(0, result)
				return 1
			}
			panic(fmt.Sprintf("attempt to mod a '%s' with a '%s'", a.Type(), b.Type()))
		}
		if cv1.IsInt() && cv2.IsInt() {
			i1, i2 := cv1.AsInt(), cv2.AsInt()
			if i2 == 0 {
				// Bare error (no source position): raised inside the string
				// arithmetic metamethod's C frame in reference Lua. See the
				// floor-div case above for the rationale.
				panic(errors.New("attempt to perform 'n%0'"))
			}
			if i2 == -1 {
				v.Set(0, vm.NewInt(0))
				return 1
			}
			r := i1 % i2
			if r != 0 && (r^i2) < 0 {
				r += i2
			}
			v.Set(0, vm.NewInt(r))
			return 1
		}
		n1, _ := cv1.ToNumber()
		n2, _ := cv2.ToNumber()
		result := math.Mod(n1, n2)
		if result != 0 && (result < 0) != (n2 < 0) {
			result += n2
		}
		if math.IsNaN(result) {
			// C's fmod returns a negative NaN ("-nan"); Go's math.Mod
			// returns a positive NaN. Match the VM's luaNumMod fix so the
			// string-coerced path agrees with the direct-float path.
			result = math.Copysign(math.NaN(), -1)
		}
		v.Set(0, vm.NewFloat(result))
		return 1
	}
}

// stringMetaUnm is the default string unary minus metamethod.
func stringMetaUnm(v *vm.VM) int {
	a := v.Get(1)
	nv, ok := vm.StringToNumericValue(a.AsString())
	if !ok {
		panic(fmt.Sprintf("attempt to unm a '%s' with a '%s'", a.Type(), a.Type()))
	}
	if nv.IsInt() {
		v.Set(0, vm.NewInt(-nv.AsInt()))
	} else {
		v.Set(0, vm.NewFloat(-nv.AsFloat()))
	}
	return 1
}

// stringArithFallback tries the other operand's metamethod when the string
// metamethod can't coerce one of the operands. Returns (result, true) if a
// fallback metamethod was found and called successfully.
func stringArithFallback(v *vm.VM, a, b vm.Value, ok1, ok2 bool, mmName string) (vm.Value, bool) {
	// Try each non-string operand's metamethod. When both coercions fail,
	// we need to check both sides (e.g. "hello" + table_with___add).
	for _, other := range [2]vm.Value{a, b} {
		// Skip strings (would recurse back to us)
		if other.IsString() {
			continue
		}
		mm := v.GetMetafield(other, mmName)
		if !mm.IsNil() {
			// Reference trymt makes a plain lua_call from a C function:
			// the metamethod cannot yield, and its error propagates as
			// raised, whatever its value.
			exitNonYieldable := v.EnterNonYieldable()
			results, err := v.ProtectedCallNoTBCClose(mm, []vm.Value{a, b})
			exitNonYieldable()
			if err != nil {
				panic(err)
			}
			if len(results) > 0 {
				return results[0], true
			}
			return vm.Nil, true
		}
	}
	return vm.Nil, false
}

func coerceToNumber(val vm.Value) (vm.Value, bool) {
	if val.IsInt() || val.IsFloat() {
		return val, true
	}
	if val.IsString() {
		nv, ok := vm.StringToNumericValue(val.AsString())
		return nv, ok
	}
	return vm.Nil, false
}
