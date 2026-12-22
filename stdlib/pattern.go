package stdlib

import (
	"fmt"
	"strings"
)

const luaMaxCaptures = 32
const capUnfinished = -1
const capPosition = -2
const maxMatchCalls = 200

// matchState tracks pattern matching state including captures.
// This implements the standard Lua pattern matching algorithm where
// '(' and ')' are inline markers in the pattern, and captures are
// tracked on a stack with backtracking support.
type matchState struct {
	s     string
	p     string
	level int
	depth int // recursion depth counter
	cap   [luaMaxCaptures]capSlot
}

type capSlot struct {
	init int
	slen int // length of capture, or capUnfinished/capPosition
}

// captureValue represents a resolved capture from a match.
type captureValue struct {
	str        string
	pos        int  // 1-based position (only valid when isPos is true)
	isPos      bool // true for position captures ()
	unfinished bool // true for unfinished captures (unclosed parenthesis)
}

// Unfinished captures are marked rather than causing a panic, so callers
// can decide whether to error (e.g., gsub with plain string replacement
// that doesn't reference captures should not error).

// appendCaptures appends the resolved capture values of the last match to
// dst, growing it at most once.
func (ms *matchState) appendCaptures(dst []captureValue) []captureValue {
	if n := len(dst) + ms.level; n > cap(dst) {
		dst = append(make([]captureValue, 0, n), dst...)
	}
	for i := 0; i < ms.level; i++ {
		c := ms.cap[i]
		if c.slen == capPosition {
			dst = append(dst, captureValue{isPos: true, pos: c.init + 1})
		} else if c.slen == capUnfinished {
			dst = append(dst, captureValue{unfinished: true})
		} else {
			dst = append(dst, captureValue{str: ms.s[c.init : c.init+c.slen]})
		}
	}
	return dst
}

// checkCaptures panics if any capture is unfinished. Called by find/match/gmatch
// which always need resolved captures.
func checkCaptures(caps []captureValue) {
	for _, c := range caps {
		if c.unfinished {
			panic("unfinished capture")
		}
	}
}

// matchAt tries to match the whole pattern at exactly position pos (0-based).
// Returns the end position, or -1 on failure. One matchState serves every
// start position of a search.
func (ms *matchState) matchAt(pos int) int {
	ms.level = 0
	ms.depth = 0
	return ms.match(pos, 0)
}

// match tries to match pattern starting at pp against string position si.
// Returns end position on success, -1 on failure. The depth count is not
// restored when it panics: a panic abandons the whole search.
func (ms *matchState) match(si int, pp int) int {
	ms.depth++
	if ms.depth > maxMatchCalls {
		panic("pattern too complex")
	}
	res := ms.doMatch(si, pp)
	ms.depth--
	return res
}

func (ms *matchState) doMatch(si int, pp int) int {
	for {
		if pp >= len(ms.p) {
			return si
		}

		ch := ms.p[pp]

		if ch == '(' {
			if pp+1 < len(ms.p) && ms.p[pp+1] == ')' {
				return ms.matchPosCapture(si, pp)
			}
			return ms.matchOpenCapture(si, pp)
		}

		if ch == ')' {
			return ms.matchCloseCapture(si, pp)
		}

		if ch == '$' && pp+1 == len(ms.p) {
			if si == len(ms.s) {
				return si
			}
			return -1
		}

		if ch == '%' && pp+1 < len(ms.p) {
			next := ms.p[pp+1]
			if next == 'b' {
				nsi, ok := ms.matchBalance(si, pp)
				if !ok {
					return -1
				}
				// Lua folds %b in the same frame (`p += 4; goto init`), so a
				// long run of %b does not consume match-recursion depth.
				si, pp = nsi, pp+4
				continue
			}
			if next == 'f' {
				nsi, npp, ok := ms.matchFrontier(si, pp)
				if !ok {
					return -1
				}
				// %f is zero-width and tail-folds (`p = ep; goto init`).
				si, pp = nsi, npp
				continue
			}
			if next == '0' {
				panic("invalid capture index %0")
			}
			if next >= '1' && next <= '9' {
				nsi, ok := ms.matchBackRef(si, pp)
				if !ok {
					return -1
				}
				// Back-references tail-fold (`p += 2; goto init`).
				si, pp = nsi, pp+2
				continue
			}
		}

		// Default: single element possibly followed by modifier
		elem, elemLen := getPatternElem(ms.p, pp)

		modPos := pp + elemLen
		var suffix byte
		if modPos < len(ms.p) {
			suffix = ms.p[modPos]
		}

		singleMatches := si < len(ms.s) && elem.matches(ms.s[si])

		if !singleMatches {
			// The element does not match here. For '*', '-' and '?' this is the
			// "zero repetitions" case: skip the element and its suffix and keep
			// going in the SAME frame (Lua's `p = ep + 1; goto init`), so a long
			// run of always-empty quantifiers — e.g. ("a*"):rep(250) against ""
			// — folds away without consuming match-recursion depth. Recursing
			// here instead would falsely trip the "pattern too complex" guard.
			if suffix == '*' || suffix == '-' || suffix == '?' {
				pp = modPos + 1
				continue
			}
			// '+' or no suffix: the element is required, so the match fails.
			return -1
		}

		// The element matches at least once here.
		switch suffix {
		case '*':
			return ms.matchGreedy(si, modPos+1, elem, 0)
		case '+':
			return ms.matchGreedy(si, modPos+1, elem, 1)
		case '-':
			return ms.matchLazy(si, modPos+1, elem)
		case '?':
			res := ms.match(si+1, modPos+1)
			if res != -1 {
				return res
			}
			// Try matching the rest without consuming (tail-call via continue).
			pp = modPos + 1
			continue
		default:
			// No suffix: a single required match. Advance (tail-call via continue).
			si++
			pp += elemLen
		}
	}
}

func (ms *matchState) matchOpenCapture(si, pp int) int {
	level := ms.level
	if level >= luaMaxCaptures {
		panic("too many captures")
	}
	ms.cap[level].init = si
	ms.cap[level].slen = capUnfinished
	ms.level++
	res := ms.match(si, pp+1)
	if res == -1 {
		ms.level = level
	}
	return res
}

func (ms *matchState) matchPosCapture(si, pp int) int {
	level := ms.level
	if level >= luaMaxCaptures {
		panic("too many captures")
	}
	ms.cap[level].init = si
	ms.cap[level].slen = capPosition
	ms.level++
	res := ms.match(si, pp+2)
	if res == -1 {
		ms.level = level
	}
	return res
}

func (ms *matchState) matchCloseCapture(si, pp int) int {
	l := ms.captureToClose()
	ms.cap[l].slen = si - ms.cap[l].init
	res := ms.match(si, pp+1)
	if res == -1 {
		ms.cap[l].slen = capUnfinished
	}
	return res
}

func (ms *matchState) captureToClose() int {
	for l := ms.level - 1; l >= 0; l-- {
		if ms.cap[l].slen == capUnfinished {
			return l
		}
	}
	panic("invalid pattern capture")
}

// matchBalance returns the string position just past a %bxy balanced run and
// true, or (_, false) on failure. The caller advances the pattern by 4 and
// continues in the same frame (Lua's `p += 4; goto init`), so a long run of %b
// does not consume match-recursion depth.
func (ms *matchState) matchBalance(si, pp int) (int, bool) {
	if pp+3 >= len(ms.p) {
		panic("malformed pattern (missing arguments to '%b')")
	}
	open := ms.p[pp+2]
	close := ms.p[pp+3]
	if si >= len(ms.s) || ms.s[si] != open {
		return 0, false
	}
	if open == close {
		// Same char: match from first to next occurrence
		for i := si + 1; i < len(ms.s); i++ {
			if ms.s[i] == close {
				return i + 1, true
			}
		}
		return 0, false
	}
	depth := 1
	i := si + 1
	for i < len(ms.s) && depth > 0 {
		if ms.s[i] == open {
			depth++
		} else if ms.s[i] == close {
			depth--
		}
		i++
	}
	if depth != 0 {
		return 0, false
	}
	return i, true
}

// matchFrontier returns (si, pp-past-the-set, true) when the %f frontier
// condition holds at si (it is zero-width), or (_, _, false) otherwise. The
// caller continues in the same frame (Lua's `p = ep; goto init`).
func (ms *matchState) matchFrontier(si, pp int) (int, int, bool) {
	if pp+2 >= len(ms.p) || ms.p[pp+2] != '[' {
		panic("missing '[' after '%f' in pattern")
	}
	set, setLen := parseCharSetAt(ms.p, pp+2)
	var prev byte = 0
	if si > 0 {
		prev = ms.s[si-1]
	}
	var curr byte = 0
	if si < len(ms.s) {
		curr = ms.s[si]
	}
	if set.matches(curr) && !set.matches(prev) {
		return si, pp + 2 + setLen, true
	}
	return 0, 0, false
}

// matchBackRef returns (si-past-the-backref, true) when capture %l matches at
// si, or (_, false) otherwise. The caller advances the pattern by 2 and
// continues in the same frame (Lua's `p += 2; goto init`).
func (ms *matchState) matchBackRef(si, pp int) (int, bool) {
	l := int(ms.p[pp+1] - '1')
	if l < 0 || l >= ms.level {
		panic(fmt.Sprintf("invalid capture index %%%d", l+1))
	}
	c := ms.cap[l]
	if c.slen == capUnfinished {
		panic(fmt.Sprintf("invalid capture index %%%d", l+1))
	}
	if c.slen == capPosition {
		return 0, false // position captures produce numbers, not strings; backref can't match
	}
	capStr := ms.s[c.init : c.init+c.slen]
	if si+len(capStr) > len(ms.s) {
		return 0, false
	}
	if ms.s[si:si+len(capStr)] != capStr {
		return 0, false
	}
	return si + len(capStr), true
}

// matchGreedy handles * (minCount=0) and + (minCount=1).
func (ms *matchState) matchGreedy(si, pp int, elem patternElem, minCount int) int {
	count := 0
	for si+count < len(ms.s) && elem.matches(ms.s[si+count]) {
		count++
	}
	for count >= minCount {
		res := ms.match(si+count, pp)
		if res != -1 {
			return res
		}
		count--
	}
	return -1
}

// matchLazy handles - (non-greedy zero or more).
func (ms *matchState) matchLazy(si, pp int, elem patternElem) int {
	for {
		res := ms.match(si, pp)
		if res != -1 {
			return res
		}
		if si >= len(ms.s) || !elem.matches(ms.s[si]) {
			return -1
		}
		si++
	}
}

// --- Public API ---

// patternFirstByte returns the byte every match of pattern must begin with,
// if it has one. A search may skip start positions holding any other byte: the
// match fails there before reaching the rest of the pattern, so no error in it
// could be raised either.
func patternFirstByte(pattern string) (byte, bool) {
	if len(pattern) == 0 {
		return 0, false
	}
	switch pattern[0] {
	case '(', ')', '%', '.', '[':
		return 0, false
	case '$':
		if len(pattern) == 1 {
			return 0, false
		}
	}
	if len(pattern) > 1 {
		switch pattern[1] {
		case '*', '-', '?':
			return 0, false
		}
	}
	return pattern[0], true
}

// nextStart returns the first position >= pos where a match could begin, or
// len(s) if there is none, given patternFirstByte's result.
func nextStart(s string, pos int, first byte) int {
	if i := strings.IndexByte(s[pos:], first); i >= 0 {
		return pos + i
	}
	return len(s)
}

// luaMatchFrom searches for first match of pattern in s starting from init (1-based).
// Handles ^-anchor and negative init. Returns (start0, end0, captures, found).
// start0 and end0 are 0-based; end0 is exclusive.
func luaMatchFrom(s, pattern string, init int) (int, int, []captureValue, bool) {
	if init < 0 {
		init = len(s) + init + 1
	}
	if init < 1 {
		init = 1
	}
	if init > len(s)+1 {
		return 0, 0, nil, false
	}

	anchored := false
	searchPat := pattern
	if len(searchPat) > 0 && searchPat[0] == '^' {
		anchored = true
		searchPat = searchPat[1:]
	}

	ms := matchState{s: s, p: searchPat}
	start0 := init - 1
	if anchored {
		if end := ms.matchAt(start0); end != -1 {
			return start0, end, ms.appendCaptures(nil), true
		}
		return 0, 0, nil, false
	}

	first, hasFirst := patternFirstByte(searchPat)
	for i := start0; i <= len(s); i++ {
		if hasFirst {
			i = nextStart(s, i, first)
		}
		if end := ms.matchAt(i); end != -1 {
			return i, end, ms.appendCaptures(nil), true
		}
	}
	return 0, 0, nil, false
}

// --- Pattern element types ---

type elemKind uint8

const (
	elemLiteral elemKind = iota
	elemAny
	elemClass
	elemSet
)

// patternElem is a single-character pattern element. It is a plain value that
// refers into the pattern text, so decoding one allocates nothing.
type patternElem struct {
	kind elemKind
	ch   byte   // literal byte, or lower-case class letter
	neg  bool   // complemented class or set
	set  string // body of a [...] set, without brackets and '^'
}

func (e *patternElem) matches(b byte) bool {
	switch e.kind {
	case elemLiteral:
		return b == e.ch
	case elemAny:
		return true
	case elemClass:
		return matchClass(e.ch, b) != e.neg
	default:
		return matchSet(e.set, b) != e.neg
	}
}

// matchClass reports whether b belongs to the class named by a lower-case
// class letter.
func matchClass(class, b byte) bool {
	switch class {
	case 'a':
		return isLetter(b)
	case 'd':
		return isDigit(b)
	case 's':
		return isSpace(b)
	case 'w':
		return isLetter(b) || isDigit(b)
	case 'l':
		return isLower(b)
	case 'u':
		return isUpper(b)
	case 'c':
		return isControl(b)
	case 'g':
		return isGraph(b)
	case 'p':
		return isPunct(b)
	case 'x':
		return isHex(b)
	case 'z':
		return b == 0
	}
	return b == class
}

// matchSet reports whether b belongs to the (uncomplemented) set body.
func matchSet(set string, b byte) bool {
	for i := 0; i < len(set); {
		if set[i] == '%' && i+1 < len(set) {
			switch next := set[i+1]; next {
			case 'a', 'd', 'g', 's', 'w', 'l', 'u', 'c', 'p', 'x', 'z':
				if matchClass(next, b) {
					return true
				}
			case 'A', 'D', 'G', 'S', 'W', 'L', 'U', 'C', 'P', 'X', 'Z':
				if !matchClass(next+32, b) {
					return true
				}
			default:
				if b == next {
					return true
				}
			}
			i += 2
		} else if i+2 < len(set) && set[i+1] == '-' {
			if b >= set[i] && b <= set[i+2] {
				return true
			}
			i += 3
		} else {
			if b == set[i] {
				return true
			}
			i++
		}
	}
	return false
}

// getPatternElem returns the pattern element at patPos, which must be inside
// the pattern, and its length.
func getPatternElem(pattern string, patPos int) (patternElem, int) {
	switch ch := pattern[patPos]; ch {
	case '%':
		if patPos+1 >= len(pattern) {
			panic("malformed pattern (ends with '%')")
		}
		switch next := pattern[patPos+1]; next {
		case 'a', 'd', 'g', 's', 'w', 'l', 'u', 'c', 'p', 'x', 'z':
			return patternElem{kind: elemClass, ch: next}, 2
		case 'A', 'D', 'G', 'S', 'W', 'L', 'U', 'C', 'P', 'X', 'Z':
			return patternElem{kind: elemClass, ch: next + 32, neg: true}, 2
		default:
			return patternElem{kind: elemLiteral, ch: next}, 2
		}
	case '[':
		return parseCharSetAt(pattern, patPos)
	case '.':
		return patternElem{kind: elemAny}, 1
	default:
		return patternElem{kind: elemLiteral, ch: ch}, 1
	}
}

func parseCharSetAt(pattern string, patPos int) (patternElem, int) {
	neg := false
	start := patPos + 1
	if start < len(pattern) && pattern[start] == '^' {
		neg = true
		start++
	}
	end := start
	// ] at start of set is literal (Lua 5.4 spec)
	if end < len(pattern) && pattern[end] == ']' {
		end++
	}
	for end < len(pattern) && pattern[end] != ']' {
		if pattern[end] == '%' && end+1 < len(pattern) {
			end += 2
		} else {
			end++
		}
	}
	if end >= len(pattern) {
		panic("malformed pattern (missing ']')")
	}
	return patternElem{kind: elemSet, neg: neg, set: pattern[start:end]}, end - patPos + 1
}

func isLetter(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }
func isDigit(b byte) bool  { return b >= '0' && b <= '9' }
func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}
func isLower(b byte) bool   { return b >= 'a' && b <= 'z' }
func isUpper(b byte) bool   { return b >= 'A' && b <= 'Z' }
func isControl(b byte) bool { return b < 32 || b == 127 }
func isPunct(b byte) bool {
	return (b >= 0x21 && b <= 0x2F) || // !"#$%&'()*+,-./
		(b >= 0x3A && b <= 0x40) || // :;<=>?@
		(b >= 0x5B && b <= 0x60) || // [\]^_`
		(b >= 0x7B && b <= 0x7E) // {|}~
}
func isGraph(b byte) bool { return b > ' ' && b < 127 } // printable non-space
func isHex(b byte) bool   { return isDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F') }
