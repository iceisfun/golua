package compiler

// regSet is a set of registers.
type regSet [4]uint64

func (s *regSet) add(r int) {
	if r >= 0 && r < 256 {
		s[r>>6] |= 1 << (r & 63)
	}
}

// addFrom adds n registers from r on.
func (s *regSet) addFrom(r, n int) {
	for i := r; i < min(r+n, 256); i++ {
		s.add(i)
	}
}

func (s *regSet) removeFrom(r, n int) {
	var t regSet
	t.addFrom(r, n)
	for i := range s {
		s[i] &^= t[i]
	}
}

func (s *regSet) union(t *regSet) {
	for i := range s {
		s[i] |= t[i]
	}
}

// anyFrom reports whether the set has a register from r on.
func (s *regSet) anyFrom(r int) bool {
	t := *s
	t.removeFrom(0, r)
	return t != regSet{}
}

// liveAfter returns, for each instruction of p, the registers that hold a value
// the function still needs when the instruction is done: those that may be read
// before they are written, and variables that a function has captured or that
// are to be closed.
//
// The code is in GoLua's encoding, and its jumps must be valid.
func liveAfter(p *Proto) []regSet {
	const all = 256
	code := p.Code
	n := len(code)

	// successors calls f for the instructions that can follow code[i].
	successors := func(i int, f func(int)) {
		inst := code[i]
		switch inst.OpCode() {
		case OP_RETURN, OP_RETURN0, OP_RETURN1:
			return
		case OP_JMP:
			f(i + 1 + inst.SJ())
			return
		case OP_TFORPREP:
			f(i + 1 + inst.Bx())
			return
		case OP_FORPREP:
			f(i + 1 + inst.Bx() + 1)
		case OP_FORLOOP, OP_TFORLOOP:
			f(i + 1 - (inst.Bx() + 1))
		case OP_LFALSESKIP:
			f(i + 2)
			return
		case OP_EQ, OP_LT, OP_LE, OP_EQK, OP_EQI, OP_LTI, OP_LEI, OP_GTI, OP_GEI,
			OP_TEST, OP_TESTSET:
			f(i + 2)
		}
		f(i + 1)
	}

	// Captured variables. bound[i] has those in existence before code[i].
	bound := make([]regSet, n+2)
	capture := func(i int, s *regSet) {
		inst := code[i]
		switch inst.OpCode() {
		case OP_CLOSURE:
			if inst.Bx() < len(p.Protos) {
				for _, uv := range p.Protos[inst.Bx()].Upvalues {
					if uv.InStack {
						s.add(int(uv.Index))
					}
				}
			}
		case OP_TBC:
			s.add(inst.A())
		case OP_CLOSE:
			s.removeFrom(inst.A(), all)
		}
	}
	for changed := true; changed; {
		changed = false
		for i := range code {
			s := bound[i]
			capture(i, &s)
			successors(i, func(to int) {
				if to < 0 || to > n {
					return
				}
				old := bound[to]
				bound[to].union(&s)
				changed = changed || to <= i && bound[to] != old
			})
		}
	}

	// before turns the registers live after code[i] into those live before it.
	before := func(i int, s *regSet) {
		inst := code[i]
		op, a, b, c := inst.OpCode(), inst.A(), inst.B(), inst.C()
		// count is the number of registers an operand that is one more stands
		// for. Zero stands for all up to the last result of a call.
		count := func(operand int) int {
			if operand == 0 {
				return all
			}
			return operand - 1
		}
		switch op {
		case OP_MOVE, OP_UNM, OP_BNOT, OP_NOT, OP_LEN, OP_GETI, OP_GETFIELD:
			s.removeFrom(a, 1)
			s.add(b)
		case OP_LOADI, OP_LOADF, OP_LOADK, OP_LOADKX, OP_LOADFALSE, OP_LFALSESKIP, OP_LOADTRUE,
			OP_GETUPVAL, OP_GETTABUP, OP_NEWTABLE:
			s.removeFrom(a, 1)
		case OP_LOADNIL:
			s.removeFrom(a, b+1)
		case OP_SETUPVAL, OP_EQK, OP_EQI, OP_LTI, OP_LEI, OP_GTI, OP_GEI, OP_TEST, OP_RETURN1, OP_TBC:
			s.add(a)
		case OP_GETTABLE:
			s.removeFrom(a, 1)
			s.add(b)
			s.add(c)
		case OP_SETTABUP, OP_SETTABLE, OP_SETI, OP_SETFIELD:
			if inst.K() == 0 {
				s.add(c)
			}
			if op != OP_SETTABUP {
				s.add(a)
			}
			if op == OP_SETTABLE {
				s.add(b)
			}
		case OP_SELF:
			s.removeFrom(a, 2)
			s.add(b)
		case OP_CONCAT:
			s.addFrom(a, b)
		case OP_EQ, OP_LT, OP_LE:
			s.add(a)
			s.add(b)
		case OP_CALL, OP_TAILCALL:
			s.removeFrom(a, all)
			s.add(a)
			s.addFrom(a+1, count(b))
		case OP_RETURN:
			s.addFrom(a, count(b))
		case OP_FORPREP, OP_FORLOOP:
			s.removeFrom(a+3, 1)
			s.addFrom(a, 3)
		case OP_TFORCALL:
			s.removeFrom(a+4, all)
			s.addFrom(a, 3)
		case OP_TFORLOOP:
			s.add(a + 4)
		case OP_SETLIST:
			s.add(a)
			if vb := inst.VB(); vb == 0 {
				s.addFrom(a+1, all)
			} else {
				s.addFrom(a+1, vb)
			}
		case OP_CLOSURE:
			// A local function captures the register that it is put in.
			capture(i, s)
			s.removeFrom(a, 1)
		case OP_VARARG:
			s.removeFrom(a, count(c))
		default:
			if _, _, mmbin, ok := arithTags(op); ok {
				s.removeFrom(a, 1)
				s.add(b)
				if mmbin == OP_MMBIN {
					s.add(c)
				}
			}
		}
	}
	live := make([]regSet, n+2) // before each instruction
	after := make([]regSet, n)
	for changed := true; changed; {
		changed = false
		for i := n - 1; i >= 0; i-- {
			var s regSet
			if code[i].OpCode() == OP_TESTSET && i+1 < n {
				// It writes the register only if it does not skip.
				s = live[i+1]
				s.removeFrom(code[i].A(), 1)
				s.union(&live[i+2])
				after[i] = s
				s.add(code[i].B())
				if s != live[i] {
					live[i] = s
					changed = true
				}
				continue
			}
			successors(i, func(to int) {
				if to >= 0 && to <= n {
					s.union(&live[to])
				}
			})
			after[i] = s
			before(i, &s)
			if s != live[i] {
				live[i] = s
				changed = true
			}
		}
	}
	for i := range after {
		s := bound[i]
		capture(i, &s)
		after[i].union(&s)
	}
	return after
}
