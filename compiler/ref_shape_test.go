package compiler_test

// The reference VM relies on more about the code it runs than GoLua's does. It
// skips the word after a NEWTABLE without looking at it, it stops only at a
// return, it looks field names up by identity, and whatever lies above the
// register a call, a closure or a new table goes to is gone afterwards: the
// callee's frame is built there, and a collection clears the registers above
// the top of the stack. Code that breaks one of these rules works in GoLua and
// goes wrong in reference Lua only once string.dump has carried it there, some
// of it only when a collection happens at the right moment. checkRefShape finds
// such code without running it.

import (
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"testing"

	"github.com/iceisfun/golua/v2/compiler"
	"github.com/iceisfun/golua/v2/parser"
)

// regSet is a set of registers.
type regSet [4]uint64

func (s *regSet) add(from, n int) {
	for r := from; r < from+n && r < 256; r++ {
		s[r>>6] |= 1 << (r & 63)
	}
}

func (s *regSet) remove(from, n int) {
	for r := from; r < from+n && r < 256; r++ {
		s[r>>6] &^= 1 << (r & 63)
	}
}

func (s *regSet) union(o regSet) (changed bool) {
	for i := range s {
		if o[i]&^s[i] != 0 {
			s[i] |= o[i]
			changed = true
		}
	}
	return changed
}

// max returns the highest register in the set, or -1.
func (s *regSet) max() int {
	for i := 3; i >= 0; i-- {
		if s[i] != 0 {
			return i*64 + 63 - bits.LeadingZeros64(s[i])
		}
	}
	return -1
}

// effect is what an instruction does to the registers and where it leads.
type effect struct {
	use, def regSet
	// top is the first register whose value does not survive the instruction,
	// or 256.
	top  int
	next []int
	// jumpDef is a register written only on the way to next[0].
	jumpDef regSet
}

type refShape struct {
	p    *compiler.Proto
	errs []string
}

func (s *refShape) errorf(pc int, format string, args ...any) {
	line := 0
	if pc < len(s.p.Lines) {
		line = s.p.Lines[pc]
	}
	s.errs = append(s.errs, fmt.Sprintf("function at line %d, pc %d (line %d): %s",
		s.p.LineDef, pc+1, line, fmt.Sprintf(format, args...)))
}

// openTop returns the first register the instruction before pc, which must be
// one with an open number of results, puts them in.
func (s *refShape) openTop(pc int) int {
	if pc > 0 {
		prev := s.p.Code[pc-1]
		if op := prev.OpCode(); op == compiler.OP_TAILCALL ||
			(op == compiler.OP_CALL || op == compiler.OP_VARARG) && prev.C() == 0 {
			return prev.A()
		}
	}
	s.errorf(pc, "%s up to the top does not follow an open result", compiler.OpName(s.p.Code[pc].OpCode()))
	return 0
}

// fieldKey checks that constant k can be the key of a field instruction.
func (s *refShape) fieldKey(pc, k int) {
	if c := s.p.Constants[k]; c.Type != compiler.ValString || len(c.SVal) > 40 {
		s.errorf(pc, "%s key %s is not a short string", compiler.OpName(s.p.Code[pc].OpCode()), c)
	}
}

func (s *refShape) effect(pc int, needClose bool) effect {
	p, code := s.p, s.p.Code
	inst := code[pc]
	a, b, c, k := inst.A(), inst.B(), inst.C(), inst.K()
	op := inst.OpCode()
	name := compiler.OpName(op)
	e := effect{top: 256, next: []int{pc + 1}}
	opAt := func(pc int) compiler.OpCode {
		if pc < 0 || pc >= len(code) {
			return compiler.NumOps
		}
		return code[pc].OpCode()
	}
	extraArg := func() {
		if opAt(pc+1) != compiler.OP_EXTRAARG {
			s.errorf(pc, "%s without EXTRAARG", name)
		}
		e.next = []int{pc + 2}
	}
	test := func() {
		if opAt(pc+1) != compiler.OP_JMP {
			s.errorf(pc, "%s without JMP", name)
		}
		e.next = []int{pc + 1, pc + 2}
	}
	leave := func() {
		e.next = nil
		wantK, wantC := 0, 0
		if needClose {
			wantK = 1
		}
		if p.IsVarArg && !p.HasNamedVarArg {
			wantC = p.NumParams + 1
		}
		if wantK+wantC > 0 && (op == compiler.OP_RETURN0 || op == compiler.OP_RETURN1 || k != wantK || c != wantC) {
			s.errorf(pc, "%s C=%d k=%d, want RETURN or TAILCALL with C=%d k=%d", name, c, k, wantC, wantK)
		}
	}

	switch op {
	case compiler.OP_MOVE, compiler.OP_UNM, compiler.OP_BNOT, compiler.OP_NOT, compiler.OP_LEN:
		e.use.add(b, 1)
		e.def.add(a, 1)
	case compiler.OP_LOADI, compiler.OP_LOADF, compiler.OP_LOADK, compiler.OP_LOADFALSE,
		compiler.OP_LOADTRUE, compiler.OP_GETUPVAL:
		e.def.add(a, 1)
	case compiler.OP_LOADKX:
		e.def.add(a, 1)
		extraArg()
	case compiler.OP_LFALSESKIP:
		e.def.add(a, 1)
		e.next = []int{pc + 2}
	case compiler.OP_LOADNIL:
		e.def.add(a, b+1)
	case compiler.OP_SETUPVAL, compiler.OP_TBC:
		e.use.add(a, 1)
	case compiler.OP_GETTABUP:
		s.fieldKey(pc, c)
		e.def.add(a, 1)
	case compiler.OP_GETTABLE:
		e.use.add(b, 1)
		e.use.add(c, 1)
		e.def.add(a, 1)
	case compiler.OP_GETI:
		e.use.add(b, 1)
		e.def.add(a, 1)
	case compiler.OP_GETFIELD, compiler.OP_SELF:
		s.fieldKey(pc, c)
		e.use.add(b, 1)
		e.def.add(a, 1)
		if op == compiler.OP_SELF {
			e.def.add(a+1, 1)
		}
	case compiler.OP_SETTABUP, compiler.OP_SETTABLE, compiler.OP_SETI, compiler.OP_SETFIELD:
		if k == 0 {
			e.use.add(c, 1)
		}
		if op != compiler.OP_SETTABUP {
			e.use.add(a, 1)
		}
		if op == compiler.OP_SETTABLE {
			e.use.add(b, 1)
		} else if op != compiler.OP_SETI {
			s.fieldKey(pc, b)
		}
	case compiler.OP_NEWTABLE:
		e.def.add(a, 1)
		e.top = a + 1
		extraArg()
		if (k != 0) != (opAt(pc+1) == compiler.OP_EXTRAARG && code[pc+1].Ax() != 0) {
			s.errorf(pc, "k=%d does not agree with the EXTRAARG", k)
		}
	case compiler.OP_ADDI, compiler.OP_ADDK, compiler.OP_SUBK, compiler.OP_MULK, compiler.OP_MODK,
		compiler.OP_POWK, compiler.OP_DIVK, compiler.OP_IDIVK, compiler.OP_BANDK, compiler.OP_BORK,
		compiler.OP_BXORK, compiler.OP_SHLI, compiler.OP_SHRI, compiler.OP_ADD, compiler.OP_SUB,
		compiler.OP_MUL, compiler.OP_MOD, compiler.OP_POW, compiler.OP_DIV, compiler.OP_IDIV,
		compiler.OP_BAND, compiler.OP_BOR, compiler.OP_BXOR, compiler.OP_SHL, compiler.OP_SHR:
		want := compiler.OP_MMBINK
		e.use.add(b, 1)
		switch {
		case op >= compiler.OP_ADD:
			want = compiler.OP_MMBIN
			e.use.add(c, 1)
		case op == compiler.OP_ADDI || op == compiler.OP_SHLI || op == compiler.OP_SHRI:
			want = compiler.OP_MMBINI
		}
		e.def.add(a, 1)
		if opAt(pc+1) != want {
			s.errorf(pc, "%s without %s", name, compiler.OpName(want))
		} else if mm := code[pc+1]; mm.A() != b || want == compiler.OP_MMBIN && mm.B() != c {
			s.errorf(pc, "%s operands differ from those of %s", compiler.OpName(want), name)
		}
		e.next = []int{pc + 2}
	case compiler.OP_CONCAT:
		e.use.add(a, b)
		e.def.add(a, 1)
		e.top = a + 1
	case compiler.OP_CLOSE:
	case compiler.OP_JMP:
		e.next = []int{pc + 1 + inst.SJ()}
	case compiler.OP_EQ, compiler.OP_LT, compiler.OP_LE:
		e.use.add(a, 1)
		e.use.add(b, 1)
		test()
	case compiler.OP_EQK, compiler.OP_EQI, compiler.OP_LTI, compiler.OP_LEI, compiler.OP_GTI,
		compiler.OP_GEI, compiler.OP_TEST:
		e.use.add(a, 1)
		test()
	case compiler.OP_TESTSET:
		e.use.add(b, 1)
		e.jumpDef.add(a, 1)
		test()
	case compiler.OP_CALL, compiler.OP_TAILCALL:
		if b == 0 {
			e.use.add(a, s.openTop(pc)-a)
		} else {
			e.use.add(a, b)
		}
		if op == compiler.OP_TAILCALL {
			leave()
			// Where the VM goes on when the callee is a C function that yields.
			if ret := opAt(pc + 1); ret != compiler.OP_RETURN || code[pc+1].A() != a || code[pc+1].B() != 0 {
				s.errorf(pc, "TAILCALL without a RETURN of its results")
			} else {
				s.effect(pc+1, needClose)
			}
			break
		}
		if c > 0 {
			e.def.add(a, c-1)
			e.top = a + c - 1
		} else {
			e.top = a
		}
	case compiler.OP_RETURN:
		if b == 0 {
			e.use.add(a, s.openTop(pc)-a)
		} else {
			e.use.add(a, b-1)
		}
		leave()
	case compiler.OP_RETURN0:
		leave()
	case compiler.OP_RETURN1:
		e.use.add(a, 1)
		leave()
	case compiler.OP_FORPREP:
		e.use.add(a, 3)
		e.def.add(a, 3)
		loop := pc + 1 + inst.Bx()
		if opAt(loop) != compiler.OP_FORLOOP || code[loop].A() != a {
			s.errorf(pc, "FORPREP does not lead to its FORLOOP")
		}
		e.next = []int{pc + 1, loop + 1}
	case compiler.OP_FORLOOP:
		e.use.add(a, 3)
		e.def.add(a, 1)
		e.def.add(a+2, 1)
		// Bx is one less than in reference, where it has to fit too.
		if inst.Bx()+1 > compiler.MaxArgBx {
			s.errorf(pc, "back jump too long")
		}
		if opAt(pc-inst.Bx()-1) != compiler.OP_FORPREP {
			s.errorf(pc, "FORLOOP does not lead to its FORPREP")
		}
		e.next = []int{pc + 1, pc - inst.Bx()}
	case compiler.OP_TFORPREP:
		e.use.add(a, 4)
		e.def.add(a+2, 2)
		call := pc + 1 + inst.Bx()
		if opAt(call) != compiler.OP_TFORCALL || code[call].A() != a {
			s.errorf(pc, "TFORPREP does not lead to its TFORCALL")
		}
		e.next = []int{call}
	case compiler.OP_TFORCALL:
		e.use.add(a, 2)
		e.use.add(a+3, 1)
		e.def.add(a+3, c)
		e.top = a + 3 + c
		if opAt(pc+1) != compiler.OP_TFORLOOP || code[pc+1].A() != a {
			s.errorf(pc, "TFORCALL without TFORLOOP")
		}
	case compiler.OP_TFORLOOP:
		e.use.add(a+3, 1)
		// The three state registers stay in use while the loop runs.
		e.use.add(a, 3)
		if inst.Bx()+1 > compiler.MaxArgBx {
			s.errorf(pc, "back jump too long")
		}
		if opAt(pc-inst.Bx()-1) != compiler.OP_TFORPREP {
			s.errorf(pc, "TFORLOOP does not lead to its TFORPREP")
		}
		e.next = []int{pc + 1, pc - inst.Bx()}
	case compiler.OP_SETLIST:
		if n := inst.VB(); n == 0 {
			e.use.add(a, s.openTop(pc)-a)
		} else {
			e.use.add(a, n+1)
		}
		if k != 0 {
			extraArg()
		}
	case compiler.OP_CLOSURE:
		for _, uv := range p.Protos[inst.Bx()].Upvalues {
			// A function may capture the local it is itself stored in.
			if uv.InStack && uv.Index != a {
				e.use.add(uv.Index, 1)
			}
		}
		e.def.add(a, 1)
		e.top = a + 1
	case compiler.OP_VARARG:
		if p.HasNamedVarArg {
			if k != 1 || b != p.VarArgReg {
				s.errorf(pc, "VARARG B=%d k=%d, want B=%d k=1", b, k, p.VarArgReg)
			}
			e.use.add(p.VarArgReg, 1)
		} else if k != 0 {
			s.errorf(pc, "VARARG k=%d in a function with no vararg table", k)
		}
		if c > 0 {
			e.def.add(a, c-1)
		} else {
			e.top = a
		}
	case compiler.OP_ERRNNIL:
		e.use.add(a, 1)
	case compiler.OP_VARARGPREP:
		if pc != 0 {
			s.errorf(pc, "VARARGPREP is not the first instruction")
		}
	default:
		s.errorf(pc, "unexpected %s", name)
	}
	return e
}

// checkRefShape returns what the reference VM could not cope with in p and the
// functions in it.
func checkRefShape(p *compiler.Proto) []string {
	s := &refShape{p: p}
	code := p.Code
	needClose := false
	for _, sub := range p.Protos {
		for _, uv := range sub.Upvalues {
			needClose = needClose || uv.InStack
		}
	}
	for _, inst := range code {
		needClose = needClose || inst.OpCode() == compiler.OP_TBC || inst.OpCode() == compiler.OP_TFORPREP
	}

	// Only code that can be reached matters. (The dead OP_CLOSE after a goto
	// cannot be.)
	effects := make([]effect, len(code))
	reached := make([]bool, len(code))
	for work := []int{0}; len(work) > 0; {
		pc := work[len(work)-1]
		work = work[:len(work)-1]
		if reached[pc] {
			continue
		}
		reached[pc] = true
		e := s.effect(pc, needClose)
		effects[pc] = e
		for _, next := range e.next {
			if next < 0 || next >= len(code) {
				s.errorf(pc, "%s leads out of the code", compiler.OpName(code[pc].OpCode()))
				return s.errs
			}
			work = append(work, next)
		}
		regs := e.use
		regs.union(e.def)
		regs.union(e.jumpDef)
		if top := regs.max(); top >= p.MaxStack {
			s.errorf(pc, "%s uses register %d of %d", compiler.OpName(code[pc].OpCode()), top, p.MaxStack)
		}
	}
	if len(s.errs) > 0 {
		return s.errs
	}

	// Backward liveness, to a fixed point.
	liveIn := make([]regSet, len(code))
	liveOut := make([]regSet, len(code))
	for changed := true; changed; {
		changed = false
		for pc := len(code) - 1; pc >= 0; pc-- {
			if !reached[pc] {
				continue
			}
			e := &effects[pc]
			for i, next := range e.next {
				in := liveIn[next]
				if i == 0 {
					for j := range in {
						in[j] &^= e.jumpDef[j]
					}
				}
				liveOut[pc].union(in)
			}
			in := liveOut[pc]
			for i := range in {
				in[i] = in[i]&^e.def[i] | e.use[i]
			}
			if liveIn[pc].union(in) {
				changed = true
			}
		}
	}
	// A local can also be in use through an upvalue, so all those in scope
	// count. They occupy the first registers.
	start, end := make([]int, len(code)+1), make([]int, len(code)+1)
	for _, lv := range p.Locals {
		if lv.StartPC < lv.EndPC {
			start[lv.StartPC]++
			end[lv.EndPC]++
		}
	}
	active := 0
	for pc := range code {
		active += start[pc] - end[pc]
		if !reached[pc] || effects[pc].top == 256 {
			continue
		}
		name := compiler.OpName(code[pc].OpCode())
		if r := liveOut[pc].max(); r >= effects[pc].top {
			s.errorf(pc, "%s clears registers from %d on but %d is still needed", name, effects[pc].top, r)
		}
		// The debug information keeps the locals of a generic loop's body in
		// scope at the TFORCALL, where they are dead.
		if code[pc].OpCode() != compiler.OP_TFORCALL && effects[pc].top < active {
			s.errorf(pc, "%s clears registers from %d on with %d locals in scope", name, effects[pc].top, active)
		}
	}
	for _, sub := range p.Protos {
		s.errs = append(s.errs, checkRefShape(sub)...)
	}
	return s.errs
}

func TestCompiledCodeSuitsReferenceVM(t *testing.T) {
	var files []string
	dirs := []string{"../tests", "../tests/stdlib", "../tests/doctest"}
	if dir := os.Getenv("GOLUA_REF_SHAPE_DIR"); dir != "" { // more Lua files to check
		dirs = append(dirs, dir)
	}
	for _, dir := range dirs {
		more, err := filepath.Glob(filepath.Join(dir, "*.lua"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, more...)
	}
	if len(files) < 100 {
		t.Fatalf("found only %d Lua files", len(files))
	}
	check := func(name, src string) {
		block, err := parser.Parse(name, src)
		if err != nil {
			return
		}
		p, err := compiler.Compile(name, block)
		if err != nil {
			return
		}
		if errs := checkRefShape(p); len(errs) > 0 {
			t.Errorf("%s: %d errors, the first:\n%s", name, len(errs), errs[0])
		}
	}
	for _, file := range files {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		check(file, string(src))
	}
	for _, tc := range compatCorpus {
		check(tc.name, tc.src)
	}
}
