package compiler

import (
	"encoding/binary"
	"fmt"
	"math"
)

// strippedSource is the source name of a function whose chunk has none because
// it was stripped, as reference Lua's debug.getinfo reports it.
const strippedSource = "=?"

// Undump deserializes a Lua 5.4 binary chunk into a Proto. It accepts chunks
// from PUC-Rio Lua 5.4 and GoLua's string.dump, including those that GoLua up
// to v1.1.1 wrote with its own instruction encoding.
// The data must start with the Lua binary signature ("\x1bLua").
// Returns the top-level Proto and the number of upvalues declared in the header.
func Undump(data []byte, source string) (proto *Proto, nUpvals int, retErr error) {
	u := &undumper{data: data, source: source}

	// Recover from panics (truncated chunks, overflow, etc.)
	defer func() {
		if r := recover(); r != nil {
			proto = nil
			nUpvals = 0
			if err, ok := r.(error); ok {
				retErr = err
			} else {
				retErr = fmt.Errorf("%v", r)
			}
		}
	}()

	if err := u.checkHeader(); err != nil {
		return nil, 0, err
	}
	nUp := int(u.readByte())
	p, err := u.loadFunction("", true)
	if err != nil {
		return nil, 0, err
	}
	if u.evidence.golua && u.evidence.lua54 {
		return nil, 0, u.error("mixed instruction encodings")
	}
	if u.evidence.golua {
		return p, nUp, nil
	}
	if p, err = u.translate(p); err != nil {
		return nil, 0, err
	}
	return p, nUp, nil
}

type undumper struct {
	data   []byte
	pos    int
	source string

	evidence chunkEvidence // where the chunk came from
}

// translate converts the instructions of p and its nested functions to
// GoLua's encoding.
func (u *undumper) translate(p *Proto) (*Proto, error) {
	p, err := fromLua54(p)
	if err != nil {
		return nil, u.error(err.Error())
	}
	for i, sub := range p.Protos {
		if p.Protos[i], err = u.translate(sub); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// nameStripped gives p and its nested functions the source name of a stripped
// function if they have none.
func (p *Proto) nameStripped() {
	if p.Source == "" {
		p.Source = strippedSource
	}
	for _, sub := range p.Protos {
		sub.nameStripped()
	}
}

func (u *undumper) error(msg string) error {
	name := u.source
	if name == "" {
		name = "binary string"
	}
	return fmt.Errorf("%s: bad binary format (%s)", name, msg)
}

func (u *undumper) readByte() byte {
	if u.pos >= len(u.data) {
		panic(u.error("truncated chunk"))
	}
	b := u.data[u.pos]
	u.pos++
	return b
}

func (u *undumper) readBytes(n int) []byte {
	if n < 0 || n > len(u.data)-u.pos {
		panic(u.error("truncated chunk"))
	}
	b := u.data[u.pos : u.pos+n]
	u.pos += n
	return b
}

// readUnsigned reads a variable-length unsigned integer (Lua 5.4 format).
// Each byte holds 7 data bits; the high bit (0x80) is set on the LAST byte.
func (u *undumper) readUnsigned(limit uint64) uint64 {
	var x uint64
	lim := limit >> 7
	for {
		b := u.readByte()
		if x >= lim {
			panic(u.error("integer overflow"))
		}
		x = (x << 7) | uint64(b&0x7f)
		if b&0x80 != 0 {
			break
		}
	}
	return x
}

func (u *undumper) readSize() int {
	return int(u.readUnsigned(math.MaxUint64))
}

func (u *undumper) readInt() int {
	return int(u.readUnsigned(math.MaxInt32))
}

// readCount reads an element count that will drive a slice allocation and
// verifies it cannot exceed the bytes remaining in the chunk. Every array
// element consumes at least one byte from the stream, so a count larger than
// the remaining input is necessarily a malformed chunk. Without this guard a
// corrupt count (up to ~2e9 via readInt) drives make([]T, count) straight into
// an uncatchable Go fatal OOM — a sandbox escape, since load() accepts binary
// chunks and recover() does not catch runtime.throw OOM.
func (u *undumper) readCount() int {
	n := u.readInt()
	if n > len(u.data)-u.pos {
		panic(u.error("truncated chunk"))
	}
	return n
}

func (u *undumper) readInteger() int64 {
	raw := u.readBytes(8)
	return int64(binary.LittleEndian.Uint64(raw))
}

func (u *undumper) readNumber() float64 {
	raw := u.readBytes(8)
	return math.Float64frombits(binary.LittleEndian.Uint64(raw))
}

// readStringN reads a string that may be absent.
func (u *undumper) readStringN() (s string, present bool) {
	size := u.readSize()
	if size == 0 {
		return "", false
	}
	return string(u.readBytes(size - 1)), true // stored as len+1
}

// readString reads a string, with an absent one as empty.
func (u *undumper) readString() string {
	s, _ := u.readStringN()
	return s
}

func (u *undumper) readInstruction() Instruction {
	raw := u.readBytes(4)
	return Instruction(binary.LittleEndian.Uint32(raw))
}

func (u *undumper) checkHeader() error {
	// Signature: \x1bLua
	sig := u.readBytes(4)
	if string(sig) != "\x1bLua" {
		return u.error("not a binary chunk")
	}
	// Version
	if u.readByte() != 0x54 {
		return u.error("version mismatch")
	}
	// Format
	if u.readByte() != 0 {
		return u.error("format mismatch")
	}
	// LUAC_DATA
	luacData := u.readBytes(6)
	if string(luacData) != "\x19\x93\r\n\x1a\n" {
		return u.error("corrupted chunk")
	}
	// Instruction size
	if u.readByte() != 4 {
		return u.error("Instruction size mismatch")
	}
	// Integer size
	if u.readByte() != 8 {
		return u.error("lua_Integer size mismatch")
	}
	// Number size
	if u.readByte() != 8 {
		return u.error("lua_Number size mismatch")
	}
	// LUAC_INT check
	if u.readInteger() != 0x5678 {
		return u.error("integer format mismatch")
	}
	// LUAC_NUM check
	if u.readNumber() != 370.5 {
		return u.error("float format mismatch")
	}
	return nil
}

func (u *undumper) loadFunction(parentSource string, topLevel bool) (*Proto, error) {
	p := &Proto{}

	// Source
	src, hasSource := u.readStringN()
	if !hasSource {
		src = parentSource
	}
	p.Source = src

	// Line info
	p.LineDef = u.readInt()
	p.LastLine = u.readInt()

	// Function header
	p.NumParams = int(u.readByte())
	p.IsVarArg = u.readByte() != 0
	p.MaxStack = int(u.readByte())

	// Instructions
	nCode := u.readCount()
	p.Code = make([]Instruction, nCode)
	for i := 0; i < nCode; i++ {
		p.Code[i] = u.readInstruction()
	}
	if err := u.evidence.scan(p.Code); err != nil {
		return nil, u.error(err.Error())
	}
	normalizeTags(p.Code)

	// Constants
	nK := u.readCount()
	p.Constants = make([]Value, nK)
	for i := 0; i < nK; i++ {
		t := u.readByte()
		switch t {
		case 0x00: // LUA_VNIL
			p.Constants[i] = NilValue()
		case 0x01: // LUA_VFALSE
			p.Constants[i] = BoolValue(false)
		case 0x11: // LUA_VTRUE
			p.Constants[i] = BoolValue(true)
		case 0x03: // LUA_VNUMINT
			p.Constants[i] = IntValue(u.readInteger())
		case 0x13: // LUA_VNUMFLT
			p.Constants[i] = FloatValue(u.readNumber())
		case 0x04, 0x14: // LUA_VSHRSTR, LUA_VLNGSTR
			// Reference rejects an absent string here, but it is how GoLua
			// used to write an empty one.
			p.Constants[i] = StringValue(u.readString())
		default:
			return nil, u.error(fmt.Sprintf("bad constant type %d", t))
		}
	}

	// Upvalues
	nUpvals := u.readCount()
	p.Upvalues = make([]UpvalDesc, nUpvals)
	for i := 0; i < nUpvals; i++ {
		p.Upvalues[i].InStack = u.readByte() != 0
		p.Upvalues[i].Index = int(u.readByte())
		u.readByte() // kind (unused in our Proto)
	}

	// Nested protos
	nProtos := u.readCount()
	p.Protos = make([]*Proto, nProtos)
	for i := 0; i < nProtos; i++ {
		sub, err := u.loadFunction(p.Source, false)
		if err != nil {
			return nil, err
		}
		p.Protos[i] = sub
	}

	// Debug info
	// Line info (one per instruction): signed byte deltas; an ABSLINEINFO
	// (-0x80) entry takes its absolute line from the abslineinfo table.
	nLineInfo := u.readCount()
	if topLevel && !hasSource && nLineInfo == 0 {
		// The chunk was stripped. (With line information, it is one from an
		// earlier GoLua whose source name is empty.) The nested functions have
		// taken their name from here as well, unless they have their own.
		p.nameStripped()
	}
	var deltas []int8
	if nLineInfo > 0 {
		deltas = make([]int8, nLineInfo)
		for i := 0; i < nLineInfo; i++ {
			deltas[i] = int8(u.readByte())
		}
	}

	// Absolute line info
	nAbsLineInfo := u.readCount()
	absPCs := make([]int, nAbsLineInfo)
	absLines := make([]int, nAbsLineInfo)
	for i := 0; i < nAbsLineInfo; i++ {
		absPCs[i] = u.readInt()
		absLines[i] = u.readInt()
	}

	if nLineInfo > 0 {
		p.Lines = make([]int, nLineInfo)
		prev := p.LineDef
		absIdx := 0
		for i := 0; i < nLineInfo; i++ {
			if deltas[i] == -0x80 && nAbsLineInfo == 0 {
				// GoLua used to write every delta in a byte, big ones wrapped.
				prev -= 0x80
			} else if deltas[i] == -0x80 {
				for absIdx < nAbsLineInfo && absPCs[absIdx] < i {
					absIdx++
				}
				if absIdx >= nAbsLineInfo || absPCs[absIdx] != i {
					// Malformed chunk: marker with no matching absolute
					// entry. Keep this a catchable load error.
					panic(u.error("bad absolute line info"))
				}
				prev = absLines[absIdx]
				absIdx++
			} else {
				prev += int(deltas[i])
			}
			p.Lines[i] = prev
		}
	}

	// Local variables
	nLocVars := u.readCount()
	if nLocVars > 0 {
		p.Locals = make([]LocalVar, nLocVars)
		for i := 0; i < nLocVars; i++ {
			p.Locals[i].Name = u.readString()
			p.Locals[i].StartPC = u.readInt()
			p.Locals[i].EndPC = u.readInt()
		}
	}

	// Upvalue names
	nUpvalNames := u.readInt()
	if nUpvalNames != 0 {
		for i := 0; i < len(p.Upvalues); i++ {
			p.Upvalues[i].Name = u.readString()
		}
	}

	return p, nil
}
