package compiler

import (
	"slices"

	"github.com/iceisfun/golua/ast"
)

// This file holds control-flow statement lowering: if/elseif/else, the loop
// forms (while, repeat, numeric for, generic for), do-blocks, break, and the
// conditional-jump helpers they share. Split out of compile_stmt.go.

// blockEndLine returns the line of the last token of a block, or openLine, the
// line of the keyword that opens it, when the block is empty. Reference Lua
// emits the jump that leaves a block having just read that token, so the jump
// carries its line whether or not anything in the block emitted code.
func blockEndLine(b *ast.Block, openLine int) int {
	if b == nil || len(b.Stmts) == 0 {
		return openLine
	}
	last := b.Stmts[len(b.Stmts)-1]
	if lbl, ok := last.(*ast.LabelStmt); ok {
		return lbl.P.Line // EndLine is that of the token after the label
	}
	if end := last.End(); end.Line > 0 {
		return end.Line
	}
	return stmtEndLine(last)
}

// compileIfStmt compiles "if cond then ... elseif ... else ... end".
func (c *compiler) compileIfStmt(s *ast.IfStmt) {
	fs := c.fs

	var exitJumps []int
	branch := func(cond ast.Expr, thenLine int, then *ast.Block, last bool) {
		onlyBreak := isOnlyBreak(then)
		var constOperand ast.Expr
		if onlyBreak {
			// A constant that always takes the break is still loaded and tested
			// in reference Lua. The load also keeps the jumps that lead here
			// from being threaded past the line of this break.
			constOperand = c.lastOperandTrue(cond)
			fs.loadedConst = constOperand
		}
		falseJumps := c.compileCond(cond, thenLine) // past the then-block
		fs.loadedConst = nil
		if n := len(falseJumps); n > 0 && onlyBreak && constOperand == nil {
			// Reference Lua makes the break itself the conditional jump, so a
			// false condition falls through to the next statement. If that is a
			// jump too, it must run for a line hook to report its line. The
			// jumps of the operands before the last do skip it in reference Lua.
			fs.unthreaded = append(fs.unthreaded, falseJumps[n-1])
		}
		fs.enterScope(false)
		c.compileBlock(then)
		c.leaveScope(thenLine)
		if !last {
			exitJumps = append(exitJumps, fs.emitJump(blockEndLine(then, thenLine)))
		}
		c.patchJumps(falseJumps)
	}

	branch(s.Cond, s.ThenLine, s.Then, len(s.ElseIfs) == 0 && s.Else == nil)
	for i, elif := range s.ElseIfs {
		branch(elif.Cond, elif.ThenLine, elif.Then, i == len(s.ElseIfs)-1 && s.Else == nil)
	}
	if s.Else != nil {
		fs.enterScope(false)
		c.compileBlock(s.Else)
		c.leaveScope(s.P.Line)
	}

	c.patchJumps(exitJumps)
}

// isOnlyBreak reports whether a then-block is nothing but a break, which may be
// followed by semicolons.
func isOnlyBreak(b *ast.Block) bool {
	if b == nil || len(b.Stmts) == 0 {
		return false
	}
	for _, s := range b.Stmts[1:] {
		if _, ok := s.(*ast.EmptyStmt); !ok {
			return false
		}
	}
	_, ok := b.Stmts[0].(*ast.BreakStmt)
	return ok
}

// lastOperandTrue returns the last and/or operand of a condition if it is a
// constant that lets the condition hold, for which condJumps emits no test, and
// nil otherwise.
func (c *compiler) lastOperandTrue(cond ast.Expr) ast.Expr {
	want := true
	for {
		switch e := unparen(cond).(type) {
		case *ast.UnopExpr:
			if e.Op == "not" {
				cond, want = e.Operand, !want
				continue
			}
		case *ast.BinopExpr:
			if e.Op == "and" || e.Op == "or" {
				cond = e.Right
				continue
			}
		}
		cond = unparen(cond)
		if truthy, isConst := c.constTruth(cond); isConst && truthy == want {
			return cond
		}
		return nil
	}
}

// compileCond compiles cond for its truth value alone, as the condition of an
// if, while or repeat. Control falls through when the condition is true; the
// returned jumps are the ones taken when it is false, for the caller to patch.
//
// line is the line of the last token read when the condition is tested. Lua 5.4
// reads the `then` of an if before that, but not the `do` of a while.
func (c *compiler) compileCond(cond ast.Expr, line int) []int {
	return c.condJumps(cond, false, line, nil, nil)
}

// condEndLine returns the line of the last token of a condition.
func condEndLine(cond ast.Expr) int {
	if end := cond.End(); end.Line > 0 {
		return end.Line
	}
	return exprEndLine(cond) // node built without an end position
}

// constTruth reports whether expr is a compile-time constant (a literal, folded
// arithmetic or an inlined <const> local), and whether that constant is true.
func (c *compiler) constTruth(expr ast.Expr) (truthy, isConst bool) {
	v, isConst := Value{}, false
	if name, ok := expr.(*ast.NameExpr); ok {
		v, isConst = lookupInlinedAny(c.fs, name.Name)
	} else {
		v, isConst = c.tryFoldConstScalar(expr)
	}
	return isConst && v.Type != ValNil && v.Type != ValFalse, isConst
}

// condJumps emits code that jumps when cond is true (when == true) or false
// (when == false) and falls through otherwise. It appends the pcs of the jumps
// it emitted to jumps and returns them, unpatched.
//
// No boolean is materialized for `and`, `or`, `not` or a comparison, whatever
// their nesting: each leaf emits one instruction with OP_TEST's "skip the next
// instruction if the result ~= k" convention, followed by its jump, and the
// operators only decide where the jumps go. This is the code reference Lua
// gets from luaK_goiftrue/luaK_goiffalse and its two jump lists.
//
// line is the line of the last token read when the outcome of cond is tested,
// which is where reference Lua puts the test and its jump: the operator's line
// for the left operand of and/or, the caller's line otherwise. A
// comparison is the exception, being emitted once its right operand is read.
//
// nots holds the lines of the `not`s around cond that the caller has removed
// (and accounted for in when), innermost first; it is nil if there are none.
// Like reference Lua, a leaf runs all of them but the outermost.
func (c *compiler) condJumps(cond ast.Expr, when bool, line int, nots, jumps []int) []int {
	fs := c.fs
	if c.exprDepth >= maxExprDepth {
		c.exprTooDeep(cond)
		return jumps
	}
	c.exprDepth++
	defer func() { c.exprDepth-- }()

	// Parentheses are transparent here, since every leaf below consumes
	// exactly one value, and `not` only flips the sense of the jump.
	outer := nots
	nots = nil
	for {
		cond = unparen(cond)
		e, ok := cond.(*ast.UnopExpr)
		if !ok || e.Op != "not" {
			break
		}
		cond, when = e.Operand, !when
		nots = append(nots, condEndLine(e.Operand))
	}
	slices.Reverse(nots)
	nots = append(nots, outer...)

	if e, ok := cond.(*ast.BinopExpr); ok {
		switch {
		case e.Op == "and" || e.Op == "or":
			return c.condShortCircuit(e, when, line, nots, jumps)
		case isComparisonOp(e.Op):
			line = exprEndLine(e)
			c.compileComparisonTest(e, when, line)
			return append(jumps, fs.emitJump(line))
		}
	}

	// A constant that can never take the jump needs no test.
	if truthy, isConst := c.constTruth(cond); isConst && truthy != when {
		if cond == fs.loadedConst {
			reg := fs.reserveReg()
			fs.emit(ABC(OP_LOADTRUE, reg, 0, 0, 0), line)
			fs.freeReg = reg
		}
		return jumps
	}

	// TEST and NOT only read their operand, so a local is used in place.
	temp := fs.freeReg
	reg, inPlace := plainLocalReg(fs, cond)
	if !inPlace {
		reg = temp
		c.compileExprToReg(cond, reg)
	}
	if len(nots) > 1 {
		if inPlace {
			fs.reserveReg()
		}
		for _, notLine := range nots[:len(nots)-1] {
			fs.emit(ABC(OP_NOT, temp, reg, 0, 0), notLine)
			reg, when = temp, !when
		}
	}
	k := 1
	if !when {
		k = 0
	}
	fs.emit(ABC(OP_TEST, reg, 0, 0, k), line)
	// The register is a temporary needed only by the TEST. Left allocated, it
	// would push the locals of the body to higher registers.
	fs.freeReg = temp
	return append(jumps, fs.emitJump(line))
}

// condShortCircuit is condJumps for an and/or expression. A chain of the same
// operator leans to the left and is limited only by the size of the source, so
// it is walked with a slice rather than by recursion.
func (c *compiler) condShortCircuit(e *ast.BinopExpr, when bool, line int, nots, jumps []int) []int {
	spine := []*ast.BinopExpr{e}
	for {
		left, ok := unparen(spine[len(spine)-1].Left).(*ast.BinopExpr)
		if !ok || left.Op != e.Op {
			break
		}
		spine = append(spine, left)
	}

	// Every operand but the last decides the whole expression when it is true
	// (or) or false (and). If that is the outcome being jumped on, its jumps
	// join the result; if not, they lead to the fall-through just past the
	// last operand.
	decisive := e.Op == "or"
	var through []int
	left := func(operand ast.Expr, opLine int) {
		if decisive == when {
			jumps = c.condJumps(operand, decisive, opLine, nil, jumps)
		} else {
			through = c.condJumps(operand, decisive, opLine, nil, through)
		}
	}
	last := len(spine) - 1
	left(spine[last].Left, spine[last].P.Line)
	for i := last; i > 0; i-- {
		left(spine[i].Right, spine[i-1].P.Line)
	}
	jumps = c.condJumps(e.Right, when, line, nots, jumps)
	c.patchJumps(through)
	return jumps
}

// ---------------------------------------------------------------------------
// While
// ---------------------------------------------------------------------------

// isConstTrue reports whether expr is the literal constant `true`.
// Used by compileWhileStmt to optimize `while true do ... end` into
// an unconditional loop (no condition test), matching reference Lua 5.4.
func isConstTrue(expr ast.Expr) bool {
	_, ok := expr.(*ast.TrueExpr)
	return ok
}

// compileWhileStmt compiles "while cond do ... end".
func (c *compiler) compileWhileStmt(s *ast.WhileStmt) {
	fs := c.fs
	line := s.P.Line
	doLine := s.DoLine
	if doLine == 0 { // node built without the position of its 'do'
		doLine = exprEndLine(s.Cond)
	}

	// Optimization: `while true do ... end` emits no condition test,
	// matching reference Lua 5.4. The loop body executes unconditionally
	// and the back-jump targets the first body instruction directly.
	if isConstTrue(s.Cond) {
		loopStart := fs.pc()
		fs.enterScope(true)

		// Body
		c.compileBlock(s.Body)

		// Close upvalues for body locals before jumping back.
		scope := fs.scopes[len(fs.scopes)-1]
		if fs.needsClose(scope.nLocals) {
			// __close fires here; attribute to the last body statement
			// (ls->lastline in reference Lua), not the 'while' line.
			fs.emit(ABC(OP_CLOSE, scope.baseReg, 0, 0, 0), c.fs.blockLastLine)
		}

		// Jump back to loop start (unconditional).
		backJump := fs.emitJump(blockEndLine(s.Body, doLine))
		offset := loopStart - (fs.pc()) // negative
		if offset > MaxSJ || offset < MinSJ {
			c.error(nil, errControlStructureTooLong)
		} else {
			fs.proto.Code[backJump] = fs.proto.Code[backJump].SetSJ(offset)
		}

		c.leaveScope(line)
		return
	}

	loopStart := fs.pc()
	fs.enterScope(true)

	// Test condition
	exitJumps := c.compileCond(s.Cond, condEndLine(s.Cond))

	// Body
	c.compileBlock(s.Body)

	// Close upvalues for body locals before jumping back.
	// This ensures each iteration gets its own closed upvalue copy.
	scope := fs.scopes[len(fs.scopes)-1]
	if fs.needsClose(scope.nLocals) {
		// __close fires here; attribute to the last body statement
		// (ls->lastline in reference Lua), not the 'while' line.
		fs.emit(ABC(OP_CLOSE, scope.baseReg, 0, 0, 0), c.fs.blockLastLine)
	}

	// Jump back to the condition.
	backJump := fs.emitJump(blockEndLine(s.Body, doLine))
	offset := loopStart - (fs.pc()) // negative
	if offset > MaxSJ || offset < MinSJ {
		c.error(nil, errControlStructureTooLong)
	} else {
		fs.proto.Code[backJump] = fs.proto.Code[backJump].SetSJ(offset)
	}

	c.leaveScope(line)
	c.patchJumps(exitJumps)
}

// ---------------------------------------------------------------------------
// Repeat
// ---------------------------------------------------------------------------

// compileRepeatStmt compiles "repeat ... until cond".
func (c *compiler) compileRepeatStmt(s *ast.RepeatStmt) {
	fs := c.fs
	line := s.P.Line

	loopStart := fs.pc()
	fs.enterScope(true)

	// Use labelEndOpt=false because the until condition can reference
	// body locals -- labels at the end of a repeat block must NOT treat
	// preceding locals as out of scope.
	c.compileBlockWith(s.Body, false, s.Cond.Pos().Line)

	if isConstTrue(s.Cond) {
		// The loop exits after one pass; __close fires at scope exit, which
		// reference Lua attributes to the until-condition line (ls->lastline
		// after the condition is consumed), not the body's last statement.
		// Emit the firing OP_CLOSE explicitly at that line, mirroring the
		// generic path; leaveScope's cleanup close is a runtime no-op on the
		// already-closed TBC slot.
		scope := fs.scopes[len(fs.scopes)-1]
		if fs.needsClose(scope.nLocals) {
			fs.emit(ABC(OP_CLOSE, scope.baseReg, 0, 0, 0), s.Cond.Pos().Line)
		}
		c.leaveScope(line)
		return
	}

	// Evaluate condition (may reference body locals; operands are read in
	// place, which is safe — nothing below clears them). The jumps are taken
	// when the condition is falsy (keep looping); it falls through when it is
	// truthy (exit).
	backJumps := c.compileCond(s.Cond, condEndLine(s.Cond))
	condLine := condEndLine(s.Cond)

	// Close upvalues for body locals before repeating, so each iteration gets
	// its own closed upvalue copy. A test and its JMP must stay adjacent, so
	// — like reference Lua (lparser.c repeatstat) — the OP_CLOSE lives in a
	// stub on the repeat path: the truthy fall-through jumps over it, and the
	// exit path closes just past it. needsClose is queried only now because
	// compiling the condition itself can capture a body local
	// (`until (function() return x end)()`).
	scope := fs.scopes[len(fs.scopes)-1]
	if fs.needsClose(scope.nLocals) {
		exitJump := fs.emitJump(condLine) // truthy fall-through: skip the stub
		c.patchJumps(backJumps)           // falsy path lands on the stub
		fs.emit(ABC(OP_CLOSE, scope.baseReg, 0, 0, 0), condLine)
		backJumps = []int{fs.emitJump(condLine)} // ... then jump back
		c.patchJump(exitJump)
		// Exit path: fire __close here, attributed to the until-condition
		// line as before. leaveScope's cleanup close below is a runtime
		// no-op on the already-closed slot.
		fs.emit(ABC(OP_CLOSE, scope.baseReg, 0, 0, 0), condLine)
	}

	for _, jpc := range backJumps {
		offset := loopStart - (jpc + 1)
		if offset > MaxSJ || offset < MinSJ {
			c.error(nil, errControlStructureTooLong)
			break
		}
		fs.proto.Code[jpc] = fs.proto.Code[jpc].SetSJ(offset)
	}

	// Fall through here when condition is true (exit loop)
	c.leaveScope(line)
}

// ---------------------------------------------------------------------------
// Do block
// ---------------------------------------------------------------------------

// compileDoStmt compiles "do ... end" — creates a new scope for the body.
func (c *compiler) compileDoStmt(s *ast.DoStmt) {
	c.fs.enterScope(false)
	c.compileBlock(s.Body)
	endLine := s.EndLine
	if endLine == 0 {
		endLine = s.P.Line
	}
	c.leaveScope(endLine)
}

// ---------------------------------------------------------------------------
// Numeric for
// ---------------------------------------------------------------------------

// compileForNumStmt compiles "for i = start, stop, step do ... end".
// Uses FORPREP/FORLOOP opcodes with 4 internal registers (init, limit, step, i).
func (c *compiler) compileForNumStmt(s *ast.ForNumStmt) {
	fs := c.fs
	line := s.P.Line

	fs.enterScope(true)

	// Reserve 4 registers: (internal) init, limit, step, (external) i
	base := fs.freeReg

	// Compile init, limit, step into base, base+1, base+2
	c.compileExprToReg(s.Start, base)
	fs.freeReg = base + 1
	if fs.freeReg > fs.maxReg {
		fs.maxReg = fs.freeReg
	}

	c.compileExprToReg(s.Stop, base+1)
	fs.freeReg = base + 2
	if fs.freeReg > fs.maxReg {
		fs.maxReg = fs.freeReg
	}

	if s.Step != nil {
		c.compileExprToReg(s.Step, base+2)
	} else {
		fs.emit(AsBx(OP_LOADI, base+2, 1), line) // default step = 1
	}
	fs.freeReg = base + 3
	if fs.freeReg > fs.maxReg {
		fs.maxReg = fs.freeReg
	}

	// FORPREP — jumps to FORLOOP if not to run. Reference Lua attributes the
	// instruction (and thus any "bad 'for' limit/initial value/step" or
	// "'for' step is zero" runtime error) to the line of the 'do' keyword, not
	// the 'for' keyword, since luaK_code stamps it with lastline after 'do' is
	// consumed.
	prepLine := s.DoLine
	if prepLine == 0 {
		prepLine = line
	}
	forPrepPC := fs.emit(ABx(OP_FORPREP, base, 0), prepLine)

	// The loop variable is at base+3
	fs.freeReg = base + 4
	if fs.freeReg > fs.maxReg {
		fs.maxReg = fs.freeReg
	}
	fs.checkRegLimit()

	// Add internal for loop variables as hidden locals to protect their registers
	// This ensures freeReg won't be reset below base+4 during the loop body
	fs.checkVarLimitAt(4, line, "for")
	fs.addLocal(localVar{name: forStateVarName, reg: base, startPC: fs.pc()})
	fs.addLocal(localVar{name: forStateVarName, reg: base + 1, startPC: fs.pc()})
	fs.addLocal(localVar{name: forStateVarName, reg: base + 2, startPC: fs.pc()})

	// Add the loop variable as a local
	fs.addLocal(localVar{
		name:    s.Name.Name,
		reg:     base + 3,
		startPC: fs.pc(),
	})
	// The 3 for-state slots and the loop variable stay live across a
	// body-end label (see scopeInfo.headerLocals).
	fs.scopes[len(fs.scopes)-1].headerLocals = 4

	// Body
	c.compileBlock(s.Body)

	// Close upvalues at the loop variable (base+3) and above before looping back,
	// but only if any variable from the loop variable onwards was captured by an
	// inner closure or has a <close> attribute. Skipping CLOSE when not needed
	// avoids inflating instruction counts (which affects debug count hooks).
	needClose := false
	for i := len(fs.locals) - 1; i >= 0; i-- {
		// Inlined <const> locals consume no register (reg = -1); they must be
		// skipped rather than terminating the scan, otherwise a captured loop
		// variable or a <close> local appended below one is never seen and the
		// per-iteration OP_CLOSE is wrongly omitted.
		if fs.locals[i].inlined {
			continue
		}
		if fs.locals[i].reg < base+3 {
			break
		}
		if fs.locals[i].captured || fs.locals[i].attrib == attribClose {
			needClose = true
			break
		}
	}
	if needClose {
		// __close fires here; attribute to the last body statement
		// (ls->lastline in reference Lua), not the 'for' line.
		fs.emit(ABC(OP_CLOSE, base+3, 0, 0, 0), c.fs.blockLastLine)
	}

	// FORLOOP — jumps back to just after FORPREP
	loopPC := fs.emit(ABx(OP_FORLOOP, base, 0), line)

	// Patch FORPREP to jump to FORLOOP
	bodyLen := loopPC - forPrepPC - 1
	if bodyLen > MaxArgBx {
		c.error(nil, errControlStructureTooLong)
	}
	fs.proto.Code[forPrepPC] = fs.proto.Code[forPrepPC].SetBx(bodyLen)

	// Patch FORLOOP to jump back
	fs.proto.Code[loopPC] = fs.proto.Code[loopPC].SetBx(bodyLen)

	c.leaveScope(line)
}

// ---------------------------------------------------------------------------
// Generic for
// ---------------------------------------------------------------------------

// compileForInStmt compiles "for k, v in iter do ... end".
// Uses TFORPREP/TFORCALL/TFORLOOP with 4 control registers + loop variables.
func (c *compiler) compileForInStmt(s *ast.ForInStmt) {
	fs := c.fs
	line := s.P.Line

	fs.enterScope(true)

	// Reserve 4 control registers: iterator, state, control, closing
	base := fs.freeReg

	// Compile iterator expressions into base, base+1, base+2, base+3
	// The 4th value (base+3) is the to-be-closed variable per Lua 5.4
	nIter := len(s.Iters)
	if nIter == 1 && isMultiRet(s.Iters[0]) {
		// Single multi-return expression (e.g., pairs(t)) - ask for 4 results
		c.compileExprMultiRet(s.Iters[0], 4)
		fs.freeReg = base + 4
		if fs.freeReg > fs.maxReg {
			fs.maxReg = fs.freeReg
		}
	} else {
		for i, iter := range s.Iters {
			if i < 4 {
				isLast := i == nIter-1
				if isLast && isMultiRet(iter) {
					// Last expression is multires — expand to fill remaining control slots.
					remaining := 4 - i
					fs.freeReg = base + i
					c.compileExprMultiRet(iter, remaining)
					fs.freeReg = base + 4
					if fs.freeReg > fs.maxReg {
						fs.maxReg = fs.freeReg
					}
				} else {
					c.compileExprToReg(iter, base+i)
					fs.freeReg = base + i + 1
					if fs.freeReg > fs.maxReg {
						fs.maxReg = fs.freeReg
					}
				}
			} else {
				// Lua 5.4 still evaluates extra explist expressions for side
				// effects even though only the first four results seed the loop.
				tmp := fs.freeReg
				c.compileExprToReg(iter, tmp)
				fs.freeReg = tmp
			}
		}
		// Fill missing with nil (only needed when last expr was not multires)
		lastFillsRemaining := nIter > 0 && nIter <= 4 && isMultiRet(s.Iters[nIter-1])
		for i := nIter; i < 4 && !lastFillsRemaining; i++ {
			fs.emit(ABC(OP_LOADNIL, base+i, 0, 0, 0), line)
			fs.freeReg = base + i + 1
			if fs.freeReg > fs.maxReg {
				fs.maxReg = fs.freeReg
			}
		}
	}
	fs.freeReg = base + 4
	if fs.freeReg > fs.maxReg {
		fs.maxReg = fs.freeReg
	}

	// Add internal for-in variables as hidden locals to protect their registers.
	// These must be registered BEFORE OP_TBC so localName() can resolve the
	// variable name at the TBC instruction's PC.
	localStartPC := fs.pc()
	fs.checkVarLimitAt(4+len(s.Names), line, "in")
	fs.addLocal(localVar{name: forStateVarName, reg: base, startPC: localStartPC})
	fs.addLocal(localVar{name: forStateVarName, reg: base + 1, startPC: localStartPC})
	fs.addLocal(localVar{name: forStateVarName, reg: base + 2, startPC: localStartPC})
	fs.addLocal(localVar{name: forStateVarName, reg: base + 3, startPC: localStartPC, attrib: attribClose})

	// Mark base+3 as to-be-closed (the 4th return from iterator factory)
	fs.emit(ABC(OP_TBC, base+3, 0, 0, 0), line)

	// TFORPREP
	tforPrepPC := fs.emit(ABx(OP_TFORPREP, base, 0), line)

	// Loop variables start at base+4.
	// Record their index in fs.locals now, before the body adds more locals:
	// computing it after compileBlock would include body locals that are still
	// active at the fixup point (leaveScope removes them later), which would
	// make the visibility fixup below grab the wrong entries.
	nVars := len(s.Names)
	loopVarStart := len(fs.locals)
	for i, name := range s.Names {
		reg := base + 4 + i
		fs.freeReg = reg + 1
		if fs.freeReg > fs.maxReg {
			fs.maxReg = fs.freeReg
		}
		fs.addLocal(localVar{
			name:    name.Name,
			reg:     reg,
			startPC: fs.pc(),
		})
	}
	fs.checkRegLimit()
	// The 4 for-state slots and the loop variables stay live across a
	// body-end label (see scopeInfo.headerLocals).
	fs.scopes[len(fs.scopes)-1].headerLocals = 4 + nVars

	// Body
	c.compileBlock(s.Body)

	// Close upvalues at the loop variables (base+4) and above before next iteration.
	// This ensures each iteration gets its own closed upvalue copy.
	scope := fs.scopes[len(fs.scopes)-1]
	if fs.needsClose(scope.nLocals + 4) {
		// __close of body locals fires here; attribute to the last body
		// statement (ls->lastline in reference Lua), not the 'for' line.
		fs.emit(ABC(OP_CLOSE, base+4, 0, 0, 0), c.fs.blockLastLine)
	}

	// TFORCALL — calls the iterator. Reference (lparser.c forlist) captures the
	// line right after consuming 'in', i.e. the FIRST token of the iterator
	// explist, and fixlines OP_TFORCALL/OP_TFORLOOP to it — so an error raised
	// inside the iterator reports the explist start line.
	iterLine := line
	if len(s.Iters) > 0 {
		iterLine = s.Iters[0].Pos().Line
	}
	tforCallPC := fs.emit(ABC(OP_TFORCALL, base, 0, nVars, 0), iterLine)
	_ = tforCallPC

	// TFORLOOP — checks if control variable is nil
	tforLoopPC := fs.emit(ABx(OP_TFORLOOP, base, 0), line)

	// Patch TFORPREP to jump to TFORCALL
	bodyLen := tforCallPC - tforPrepPC - 1
	if bodyLen > MaxArgBx {
		c.error(nil, errControlStructureTooLong)
	}
	fs.proto.Code[tforPrepPC] = fs.proto.Code[tforPrepPC].SetBx(bodyLen)

	// Patch TFORLOOP to jump back to loop body (after TFORPREP)
	backLen := tforLoopPC - tforPrepPC - 1
	if backLen > MaxArgBx {
		c.error(nil, errControlStructureTooLong)
	}
	fs.proto.Code[tforLoopPC] = fs.proto.Code[tforLoopPC].SetBx(backLen)

	// Fix loop variable visibility: they should NOT be visible during the
	// TFORCALL iterator invocation (matching Lua 5.4 where loop vars start
	// after TFORCALL). Emit separate debug entries for the body range only.
	// loopVarStart was captured before the body was compiled (see above).
	bodyEnd := tforCallPC // exclusive: body ends just before TFORCALL
	for i := 0; i < nVars; i++ {
		lv := &fs.locals[loopVarStart+i]
		fs.proto.Locals = append(fs.proto.Locals, LocalVar{
			Name:    lv.name,
			StartPC: lv.startPC,
			EndPC:   bodyEnd,
		})
		// Mark as already emitted so leaveScope doesn't emit again
		lv.startPC = -1
	}

	c.leaveScope(line)
}

// ---------------------------------------------------------------------------
// Break / Goto / Labels
// ---------------------------------------------------------------------------

// compileBreakStmt compiles "break" — emits OP_CLOSE if needed, then a
// forward jump to be patched when the enclosing loop scope exits.
func (c *compiler) compileBreakStmt(s *ast.BreakStmt) {
	fs := c.fs
	scope := fs.findLoopScope()
	if scope == nil {
		c.errorAtEOF("break outside loop at line %d", s.Pos().Line)
		return
	}
	// Reference Lua compiles break as a goto to the loop block's break label,
	// which is created past that block's own OP_CLOSE — so a break that leaves
	// the scope of a captured or to-be-closed variable must close by itself.
	// Whether it does is only known when the loop block ends: a capture can sit
	// textually after the break and still run before it. Emit the close now
	// only when the answer is already yes; otherwise leave a placeholder for
	// leaveScope to activate.
	closed := fs.needsClose(scope.nLocals)
	if closed {
		fs.emit(ABC(OP_CLOSE, scope.baseReg, 0, 0, 0), s.P.Line)
	}
	jpc := fs.emitJump(s.P.Line)
	e := c.recordJumpClose(jpc, -1, scope.nLocals, scope.baseReg, s.P.Line, closed)
	scope.breakJumps = append(scope.breakJumps, e)
}
