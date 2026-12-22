package compiler

import (
	"errors"
	"fmt"
	"slices"
)

// Binary chunks carry instructions in the encoding of PUC-Rio Lua 5.4, while
// a Proto holds them in the encoding GoLua's code generator and VM use. The two
// agree on most instructions. They differ in these:
//
//   - VARARGPREP and EXTRAARG are opcodes 81 and 82 in Lua 5.4. GoLua numbers
//     them 83 and 84.
//   - MMBIN, MMBINI and MMBINK name their metamethod with an ordinal that is 6
//     higher in Lua 5.4.
//   - NEWTABLE and SETLIST have 8-bit B and C operands in Lua 5.4, extended by
//     256 times the operand of an EXTRAARG; NEWTABLE is always followed by one.
//     GoLua has 6 bits of B and 10 of C, and an EXTRAARG replaces C. SETLIST
//     counts the elements already stored in Lua 5.4 and names the first index
//     to store in GoLua.
//   - FORLOOP and TFORLOOP jump back Bx instructions in Lua 5.4, and Bx + 1 in
//     GoLua.
//   - TFORPREP marks the closing value as to-be-closed in Lua 5.4. GoLua has a
//     separate TBC before it.
//   - SELF takes its key from a constant if k is set in Lua 5.4, and always in
//     GoLua.
//
// In addition, Lua 5.4 relies on properties of its own compiler's output that
// GoLua's VM does not need. ToLua54 establishes them.
//
// GoLua releases up to v1.1.1 wrote their instructions to chunks untranslated,
// under the same header. Undump recognizes such a chunk by the instructions
// listed above: each of them can come from only one of the two compilers. See
// chunkEvidence.
const (
	lua54VarArgPrep = 81
	lua54ExtraArg   = 82
	lua54FirstTag   = 6  // TM_ADD
	lua54MaxShort   = 40 // LUAI_MAXSHORTLEN
	lua54MaxRegs    = 255
)

// refSelfKeyInReg reports whether the SELF at code[i], with k clear, is one
// from the Lua 5.4 compiler, which then has just loaded a key whose index does
// not fit C into the register after the two results. GoLua's compiler never
// loads that register there.
func refSelfKeyInReg(code []Instruction, i int) bool {
	key := code[i].A() + 2
	if code[i].C() != key {
		return false
	}
	if i >= 1 && code[i-1].OpCode() == OP_LOADK {
		return code[i-1].A() == key && code[i-1].Bx() > MaxArgC
	}
	return i >= 2 && code[i-1].OpCode() == lua54ExtraArg &&
		code[i-2].OpCode() == OP_LOADKX && code[i-2].A() == key
}

// arithTags returns the range of metamethods an arithmetic instruction can
// have in the MMBIN* that must follow it, and the opcode of the latter. ok is
// false if op is not arithmetic.
func arithTags(op OpCode) (first, last MetamethodTag, mmbin OpCode, ok bool) {
	switch {
	case op == OP_ADDI:
		return TM_ADD, TM_SUB, OP_MMBINI, true
	case op >= OP_ADDK && op <= OP_BXORK:
		tag := TM_ADD + MetamethodTag(op-OP_ADDK)
		return tag, tag, OP_MMBINK, true
	case op == OP_SHRI || op == OP_SHLI:
		return TM_SHL, TM_SHR, OP_MMBINI, true
	case op >= OP_ADD && op <= OP_SHR:
		tag := TM_ADD + MetamethodTag(op-OP_ADD)
		return tag, tag, OP_MMBIN, true
	}
	return 0, 0, 0, false
}

// chunkEvidence records which compiler the instructions of a chunk came from.
// A chunk with evidence of neither means the same in both encodings.
type chunkEvidence struct {
	lua54, golua bool
}

var (
	errBadCode     = errors.New("malformed code")
	errJumpTooLong = errors.New(errControlStructureTooLong)
)

// scan adds the evidence in the instructions of one function.
func (e *chunkEvidence) scan(code []Instruction) error {
	// isLoop reports whether code[prep] is the instruction that jumps to
	// code[to] to start the loop that uses register a.
	isLoop := func(prep int, op OpCode, a, to int) bool {
		if prep < 0 || prep >= len(code) {
			return false
		}
		p := code[prep]
		return p.OpCode() == op && p.A() == a && prep+1+p.Bx() == to
	}
	// one records evidence that must point to exactly one compiler.
	one := func(lua54, golua bool) error {
		if lua54 == golua {
			return errBadCode
		}
		e.lua54 = e.lua54 || lua54
		e.golua = e.golua || golua
		return nil
	}
	for i, inst := range code {
		var next Instruction
		hasNext := i+1 < len(code)
		if hasNext {
			next = code[i+1]
		}
		var err error
		switch op := inst.OpCode(); op {
		case OP_NEWTABLE:
			ref := hasNext && next.OpCode() == lua54ExtraArg
			err = one(ref, !ref && (inst.K() == 0 || hasNext && next.OpCode() == OP_EXTRAARG))
		case OP_SELF:
			ref := inst.K() != 0 || refSelfKeyInReg(code, i)
			err = one(ref, !ref)
		case OP_LTI, OP_LEI, OP_GTI, OP_GEI:
			if inst.C() != 0 {
				err = one(true, false)
			}
		case OP_FORLOOP:
			prep := i - inst.Bx()
			err = one(isLoop(prep, OP_FORPREP, inst.A(), i),
				isLoop(prep-1, OP_FORPREP, inst.A(), i))
		case OP_TFORLOOP:
			if i == 0 || code[i-1].OpCode() != OP_TFORCALL || code[i-1].A() != inst.A() {
				return errBadCode
			}
			prep := i - inst.Bx()
			err = one(isLoop(prep, OP_TFORPREP, inst.A(), i-1),
				isLoop(prep-1, OP_TFORPREP, inst.A(), i-1))
		case OP_TFORPREP:
			tbc := i > 0 && code[i-1].OpCode() == OP_TBC && code[i-1].A() == inst.A()+3
			err = one(!tbc, tbc)
		case lua54VarArgPrep, lua54ExtraArg:
			err = one(true, false)
		case OP_VARARGPREP, OP_EXTRAARG:
			err = one(false, true)
		default:
			if op >= NumOps {
				return errBadCode
			}
			if first, last, mmbin, ok := arithTags(op); ok {
				if !hasNext || next.OpCode() != mmbin {
					return errBadCode
				}
				tag := MetamethodTag(next.C())
				err = one(tag >= first+lua54FirstTag && tag <= last+lua54FirstTag,
					tag >= first && tag <= last || reloadedTag(tag, first, last))
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// reloadedTag reports whether tag is one from first to last after a trip
// through the undumper of a GoLua release that wrote untranslated tags, but
// translated them when reading: IDIV and above became 6 smaller.
func reloadedTag(tag, first, last MetamethodTag) bool {
	return tag+lua54FirstTag >= first && tag+lua54FirstTag <= last
}

// normalizeTags undoes what reloadedTag describes.
func normalizeTags(code []Instruction) {
	for i := 1; i < len(code); i++ {
		first, last, _, ok := arithTags(code[i-1].OpCode())
		if tag := MetamethodTag(code[i].C()); ok && reloadedTag(tag, first, last) {
			code[i] += Instruction(lua54FirstTag) << PosC
		}
	}
}

// codeWriter builds a translated instruction vector. An instruction may turn
// into any number of new ones, so jumps are resolved at the end.
type codeWriter struct {
	src   *Proto
	code  []Instruction
	lines []int
	start []int // the new index of each old instruction, and of the end
	jumps []codeJump
	pc    int // the instruction being translated
}

// codeJump is a jump, at new index from, to the old instruction to. Its offset
// operand still lacks bias.
type codeJump struct {
	from, to, bias int
}

func newCodeWriter(p *Proto) *codeWriter {
	n := len(p.Code)
	w := &codeWriter{
		src:   p,
		code:  make([]Instruction, 0, n+n/8+1),
		start: make([]int, n+1),
	}
	if len(p.Lines) == n {
		w.lines = make([]int, 0, cap(w.code))
	}
	return w
}

func (w *codeWriter) emit(inst Instruction) {
	w.code = append(w.code, inst)
	if w.lines != nil {
		line := w.src.LastLine
		if w.pc < len(w.src.Lines) {
			line = w.src.Lines[w.pc]
		}
		w.lines = append(w.lines, line)
	}
}

// jump emits inst with its jump operand set so that it reaches the old
// instruction to. The operand is the distance from the next instruction to the
// target, plus bias.
func (w *codeWriter) jump(inst Instruction, to, bias int) error {
	if to < 0 || to > len(w.src.Code) {
		return errBadCode
	}
	w.jumps = append(w.jumps, codeJump{len(w.code), to, bias})
	w.emit(inst)
	return nil
}

// finish resolves the jumps and returns the translated function: a copy of the
// source, sharing its constants and nested functions.
func (w *codeWriter) finish() (*Proto, error) {
	for _, j := range w.jumps {
		inst := w.code[j.from]
		dist := w.start[j.to] - (j.from + 1)
		switch inst.OpCode() {
		case OP_JMP:
			if dist > MaxSJ || dist < MinSJ {
				return nil, errJumpTooLong
			}
			w.code[j.from] = inst.SetSJ(dist)
			continue
		case OP_FORLOOP, OP_TFORLOOP:
			dist = -dist
		}
		if dist += j.bias; dist < 0 || dist > MaxArgBx {
			return nil, errJumpTooLong
		}
		w.code[j.from] = inst.SetBx(dist)
	}
	out := *w.src
	out.Code = w.code
	if w.lines != nil {
		out.Lines = w.lines
	}
	out.Locals = slices.Clone(w.src.Locals)
	n := len(w.src.Code)
	for i := range out.Locals {
		l := &out.Locals[i]
		l.StartPC = w.start[min(max(l.StartPC, 0), n)]
		l.EndPC = w.start[min(max(l.EndPC, 0), n)]
	}
	return &out, nil
}

// fromLua54 returns a copy of p, whose instructions are in the encoding of
// Lua 5.4, with them in GoLua's.
func fromLua54(p *Proto) (*Proto, error) {
	code := p.Code
	w := newCodeWriter(p)
	for i := 0; i < len(code); i++ {
		inst := code[i]
		w.pc = i
		w.start[i] = len(w.code)
		op, a := inst.OpCode(), inst.A()

		// The instructions with an EXTRAARG take it along.
		extra := -1
		switch op {
		case OP_LOADKX, OP_NEWTABLE, OP_SETLIST:
			if op == OP_SETLIST && inst.K() == 0 {
				break
			}
			if i+1 >= len(code) || code[i+1].OpCode() != lua54ExtraArg {
				return nil, errBadCode
			}
			i++
			w.start[i] = len(w.code)
			extra = code[i].Ax()
		}

		var err error
		switch op {
		case lua54VarArgPrep:
			w.emit(ABC(OP_VARARGPREP, a, inst.B(), inst.C(), inst.K()))
		case lua54ExtraArg:
			return nil, errBadCode // not after an instruction that takes it
		case OP_LOADKX:
			w.emit(inst)
			w.emit(Ax(OP_EXTRAARG, extra))
		case OP_NEWTABLE:
			size := inst.C()
			if inst.K() != 0 {
				size = int(min(int64(size)+int64(extra)*(MaxArgC+1), MaxArgAx))
			}
			if inst.B() > MaxArgVB {
				return nil, errBadCode
			}
			w.emit(vABC(OP_NEWTABLE, a, inst.B(), 0, 1))
			w.emit(Ax(OP_EXTRAARG, size))
		case OP_SETLIST:
			first := int64(inst.C()) + 1
			if inst.K() != 0 {
				first += int64(extra) * (MaxArgC + 1)
			}
			if inst.B() > MaxArgVB || first > MaxArgAx {
				return nil, errBadCode
			}
			if inst.K() != 0 {
				w.emit(vABC(OP_SETLIST, a, inst.B(), 0, 1))
				w.emit(Ax(OP_EXTRAARG, int(first)))
			} else {
				w.emit(vABC(OP_SETLIST, a, inst.B(), int(first), 0))
			}
		case OP_SELF:
			if inst.K() != 0 {
				w.emit(ABC(OP_SELF, a, inst.B(), inst.C(), 0))
				break
			}
			w.emit(ABC(OP_MOVE, a+1, inst.B(), 0, 0))
			w.emit(ABC(OP_GETTABLE, a, inst.B(), inst.C(), 0))
		case OP_MMBIN, OP_MMBINI, OP_MMBINK:
			tag, ok := MetamethodTagFromLua54(inst.C())
			if !ok {
				return nil, errBadCode
			}
			w.emit(ABC(op, a, inst.B(), int(tag), inst.K()))
		case OP_JMP:
			err = w.jump(inst, i+1+inst.SJ(), 0)
		case OP_FORPREP:
			err = w.jump(inst, i+1+inst.Bx()+1, -1)
		case OP_FORLOOP, OP_TFORLOOP:
			err = w.jump(inst, i+1-inst.Bx(), -1)
		case OP_TFORPREP:
			w.emit(ABC(OP_TBC, a+3, 0, 0, 0))
			err = w.jump(inst, i+1+inst.Bx(), 0)
		default:
			w.emit(inst)
		}
		if err != nil {
			return nil, err
		}
	}
	w.start[len(code)] = len(w.code)
	return w.finish()
}

// ToLua54 returns a copy of p with its instructions in the encoding of PUC-Rio
// Lua 5.4, as a binary chunk holds them. The result is for writing to a chunk
// and cannot be run. It shares the constants of p and its nested functions,
// which are not translated.
//
// It fails if p has a jump that is too long, or needs too many registers, only
// after the translation, or if p did not come from this package.
func ToLua54(p *Proto) (*Proto, error) {
	code := p.Code
	w := newCodeWriter(p)
	maxStack := max(p.MaxStack, 2)

	// Lua 5.4 closes variables and removes extra arguments on return only if
	// the instruction tells it to.
	closes := 0
	for _, sub := range p.Protos {
		for _, uv := range sub.Upvalues {
			if uv.InStack {
				closes = 1
			}
		}
	}
	for _, inst := range code {
		if inst.OpCode() == OP_TBC {
			closes = 1
		}
	}
	varArgs := 0
	if p.IsVarArg {
		if varArgs = p.NumParams + 1; varArgs > MaxArgC {
			return nil, errBadCode
		}
	}
	emitReturn := func(op OpCode, a, b int) {
		if op == OP_RETURN || closes != 0 || varArgs != 0 {
			w.emit(ABC(OP_RETURN, a, b, varArgs, closes))
		} else {
			w.emit(ABC(op, a, b, 0, 0))
		}
	}

	// longKey loads constant k into a register beyond the frame if it is a
	// string that Lua 5.4 does not accept as the key of a field instruction.
	// The register is n past the original frame.
	longKey := func(k, n int) (reg int, ok bool) {
		if k >= len(p.Constants) || len(p.Constants[k].SVal) <= lua54MaxShort {
			return 0, false
		}
		reg = p.MaxStack + n
		maxStack = max(maxStack, reg+1)
		w.emit(ABx(OP_LOADK, reg, k))
		return reg, true
	}

	// While Lua 5.4 creates a table or a function in register a, or concatenates
	// n values from a on, it takes the registers after those for unused, and
	// the garbage collector may clear them. Its compiler always works at the end
	// of the registers in use, but GoLua's does not.
	var live []regSet
	usedAfter := func(i, reg int) bool {
		if live == nil {
			live = liveAfter(p)
		}
		return live[i].anyFrom(reg)
	}
	// temps returns the first of n registers beyond the frame.
	temps := func(n int) int {
		maxStack = max(maxStack, p.MaxStack+n)
		return p.MaxStack
	}

	endReached := false // whether a jump goes to the end of the code
	jump := func(inst Instruction, to, bias int) error {
		endReached = endReached || to == len(code)
		return w.jump(inst, to, bias)
	}

	for i := 0; i < len(code); i++ {
		inst := code[i]
		w.pc = i
		w.start[i] = len(w.code)
		op, a := inst.OpCode(), inst.A()

		extra := -1
		switch op {
		case OP_LOADKX, OP_NEWTABLE, OP_SETLIST:
			if op != OP_LOADKX && inst.K() == 0 {
				break
			}
			if i+1 >= len(code) || code[i+1].OpCode() != OP_EXTRAARG {
				return nil, errBadCode
			}
			i++
			w.start[i] = len(w.code)
			extra = code[i].Ax()
		}

		var err error
		switch op {
		case OP_VARARGPREP:
			w.emit(ABC(lua54VarArgPrep, p.NumParams, 0, 0, 0))
		case OP_GETVARG, OP_ERRNNIL, OP_EXTRAARG:
			return nil, errBadCode
		case OP_LOADKX:
			w.emit(inst)
			w.emit(Ax(lua54ExtraArg, extra))
		case OP_NEWTABLE:
			size := inst.VC()
			if inst.K() != 0 {
				size = extra
			}
			reg := a
			if usedAfter(i, a+1) {
				reg = temps(1)
			}
			high := size / (MaxArgC + 1)
			w.emit(ABC(OP_NEWTABLE, reg, inst.VB(), size%(MaxArgC+1), min(high, 1)))
			w.emit(Ax(lua54ExtraArg, high))
			if reg != a {
				w.emit(ABC(OP_MOVE, a, reg, 0, 0))
			}
		case OP_CLOSURE:
			if !usedAfter(i, a+1) {
				w.emit(inst)
				break
			}
			reg := temps(1)
			w.emit(ABx(OP_CLOSURE, reg, inst.Bx()))
			w.emit(ABC(OP_MOVE, a, reg, 0, 0))
		case OP_CONCAT:
			n := inst.B()
			if !usedAfter(i, a+n) {
				w.emit(inst)
				break
			}
			reg := temps(n)
			for j := range n {
				w.emit(ABC(OP_MOVE, reg+j, a+j, 0, 0))
			}
			w.emit(ABC(OP_CONCAT, reg, n, 0, 0))
			w.emit(ABC(OP_MOVE, a, reg, 0, 0))
		case OP_SETLIST:
			stored := inst.VC() - 1
			if inst.K() != 0 {
				stored = extra - 1
			}
			if stored < 0 {
				return nil, errBadCode
			}
			high := stored / (MaxArgC + 1)
			w.emit(ABC(OP_SETLIST, a, inst.VB(), stored%(MaxArgC+1), min(high, 1)))
			if high > 0 {
				w.emit(Ax(lua54ExtraArg, high))
			}
		case OP_GETFIELD:
			if key, ok := longKey(inst.C(), 0); ok {
				inst = ABC(OP_GETTABLE, a, inst.B(), key, 0)
			}
			w.emit(inst)
		case OP_SETFIELD:
			if key, ok := longKey(inst.B(), 0); ok {
				inst = ABC(OP_SETTABLE, a, key, inst.C(), inst.K())
			}
			w.emit(inst)
		case OP_GETTABUP:
			if key, ok := longKey(inst.C(), 1); ok {
				w.emit(ABC(OP_GETUPVAL, key-1, inst.B(), 0, 0))
				inst = ABC(OP_GETTABLE, a, key-1, key, 0)
			}
			w.emit(inst)
		case OP_SETTABUP:
			if key, ok := longKey(inst.B(), 1); ok {
				w.emit(ABC(OP_GETUPVAL, key-1, a, 0, 0))
				inst = ABC(OP_SETTABLE, key-1, key, inst.C(), inst.K())
			}
			w.emit(inst)
		case OP_SELF:
			w.emit(ABC(OP_SELF, a, inst.B(), inst.C(), 1))
		case OP_MMBIN, OP_MMBINI, OP_MMBINK:
			w.emit(ABC(op, a, inst.B(), inst.C()+lua54FirstTag, inst.K()))
		case OP_EQ, OP_LT, OP_LE, OP_EQK, OP_EQI, OP_LTI, OP_LEI, OP_GTI, OP_GEI,
			OP_TEST, OP_TESTSET:
			w.emit(inst)
			// Lua 5.4 takes the next instruction for a jump without looking.
			if i+1 >= len(code) || code[i+1].OpCode() != OP_JMP {
				if err = jump(SJ(OP_JMP, 0, 0), i+1, 0); err == nil {
					err = jump(SJ(OP_JMP, 0, 0), i+2, 0)
				}
			}
		case OP_LFALSESKIP:
			if i+1 < len(code) && code[i+1].OpCode() == OP_LOADTRUE {
				w.emit(inst)
				break
			}
			// The instruction to skip may become more than one.
			w.emit(ABC(OP_LOADFALSE, a, 0, 0, 0))
			err = jump(SJ(OP_JMP, 0, 0), i+2, 0)
		case OP_TBC:
			if i+1 < len(code) && code[i+1].OpCode() == OP_TFORPREP && code[i+1].A()+3 == a {
				break // implied by TFORPREP
			}
			w.emit(inst)
		case OP_JMP:
			err = jump(inst, i+1+inst.SJ(), 0)
		case OP_FORPREP:
			err = jump(inst, i+1+inst.Bx()+1, -1)
		case OP_FORLOOP, OP_TFORLOOP:
			err = jump(inst, i+1-(inst.Bx()+1), 0)
		case OP_TFORPREP:
			if i == 0 || code[i-1].OpCode() != OP_TBC || code[i-1].A() != a+3 {
				return nil, errBadCode
			}
			err = jump(inst, i+1+inst.Bx(), 0)
		case OP_TFORCALL:
			maxStack = max(maxStack, a+4+max(3, inst.C())) // the call's frame
			w.emit(inst)
		case OP_VARARG:
			maxStack = max(maxStack, a+1)
			w.emit(inst)
		case OP_TAILCALL:
			w.emit(ABC(OP_TAILCALL, a, inst.B(), varArgs, closes))
			// If a function in C is called and yields, Lua 5.4 goes on to the
			// next instruction, which has to return the results.
			if i+1 >= len(code) || code[i+1].OpCode() != OP_RETURN ||
				code[i+1].A() != a || code[i+1].B() != 0 {
				emitReturn(OP_RETURN, a, 0)
			}
		case OP_RETURN:
			emitReturn(OP_RETURN, a, inst.B())
		case OP_RETURN0:
			emitReturn(OP_RETURN0, a, 1)
		case OP_RETURN1:
			emitReturn(OP_RETURN1, a, 2)
		default:
			if op >= NumOps {
				return nil, errBadCode
			}
			if _, _, mmbin, ok := arithTags(op); ok &&
				(i+1 >= len(code) || code[i+1].OpCode() != mmbin) {
				return nil, errBadCode
			}
			w.emit(inst)
		}
		if err != nil {
			return nil, err
		}
	}

	w.pc = len(code)
	w.start[len(code)] = len(w.code)
	// GoLua's VM returns from a function that runs off its end.
	returns := false
	if len(code) > 0 {
		switch code[len(code)-1].OpCode() {
		case OP_RETURN, OP_RETURN0, OP_RETURN1, OP_TAILCALL:
			returns = true
		}
	}
	if !returns || endReached {
		emitReturn(OP_RETURN0, 0, 1)
	}

	if maxStack > lua54MaxRegs {
		return nil, fmt.Errorf("function needs more than %d registers", lua54MaxRegs)
	}
	out, err := w.finish()
	if err != nil {
		return nil, err
	}
	out.MaxStack = maxStack
	return out, nil
}

// vABC creates an instruction with the operands of NEWTABLE and SETLIST.
func vABC(op OpCode, a, vb, vc, k int) Instruction {
	return Instruction(uint32(op)<<PosOP |
		uint32(a)<<PosA |
		uint32(vb)<<PosVB |
		uint32(vc)<<PosVC |
		uint32(k)<<PosK)
}
