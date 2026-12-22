package compiler

import (
	"fmt"
	"math"

	"github.com/iceisfun/golua/v2/ast"
	"github.com/iceisfun/golua/v2/token"
)

// stmtEndLine returns the "end line" of a statement — the line of its final
// token (the closing 'end' for block statements, the closing ')' of a trailing
// call, the until-condition line for repeat, etc.). This matches Lua 5.4's
// ls->lastline, which tracks the last consumed token, via the AST's End()
// span. A LabelStmt reports the line just past its closing '::'.
func stmtEndLine(s ast.Stmt) int {
	if lbl, ok := s.(*ast.LabelStmt); ok && lbl.EndLine != 0 {
		return lbl.EndLine
	}
	return s.End().Line
}

// stmtCloseLine is like stmtEndLine but returns the line Lua's close_func uses
// for end-of-function diagnostics (ls->lastline = last token consumed). For a
// trailing LabelStmt this is the label's own source line, NOT the next-token
// line stored in LabelStmt.EndLine (which exists only for duplicate-label
// reporting). Using EndLine here would point an unresolved-goto error at the
// blank line / EOF following the label instead of the label itself.
func stmtCloseLine(s ast.Stmt) int {
	if _, ok := s.(*ast.LabelStmt); ok {
		return s.Pos().Line
	}
	return stmtEndLine(s)
}

// preRegisterUpvalues walks an assignment target expression and pre-registers
// any upvalue references in left-to-right order. This ensures that upvalue
// indices match Lua 5.4's source order, where LHS targets are processed
// before RHS values during compilation.
func (c *compiler) preRegisterUpvalues(fs *funcState, expr ast.Expr) {
	switch e := expr.(type) {
	case *ast.NameExpr:
		// Inlined `<const>` locals are substituted at use-sites and
		// never become upvalues.
		if _, isInlined := lookupInlinedAny(fs, e.Name); isInlined {
			return
		}
		if _, isLocal := fs.lookupLocal(e.Name); !isLocal {
			c.resolveUpvalue(fs, e.Name)
		}
	case *ast.IndexExpr:
		c.preRegisterUpvalues(fs, e.Table)
		c.preRegisterUpvalues(fs, e.Key)
	case *ast.FieldExpr:
		c.preRegisterUpvalues(fs, e.Table)
	}
}

// ---------------------------------------------------------------------------
// Chunk compilation
// ---------------------------------------------------------------------------

// compileChunk creates the top-level Proto for a Lua source file. The chunk
// is compiled as a vararg function with _ENV as its first upvalue.
func (c *compiler) compileChunk(source string, block *ast.Block) *Proto {
	fs := c.newFuncState(source, nil)
	fs.maxReg = 2 // minimum

	// Top-level chunk is a vararg function
	fs.proto.IsVarArg = true
	fs.proto.NumParams = 0
	fs.proto.LineDef = 0
	fs.proto.LastLine = 0

	// _ENV is upvalue[0] for the top-level chunk
	fs.addUpvalue(envUpvalueName, true, 0)

	fs.enterScope(false)

	// Emit VARARGPREP
	line := 0
	if block != nil && len(block.Stmts) > 0 {
		line = block.Start.Line
	}
	fs.emit(ABC(OP_VARARGPREP, 0, 0, 0, 0), line)

	c.compileBlock(block)

	// Emit final return — use the end line of the last statement (e.g., the
	// 'end' keyword line for if/while/do/for/repeat), matching Lua 5.4's
	// close_func which uses ls->lastline (the last token consumed).
	lastLine := line
	if block != nil && len(block.Stmts) > 0 {
		lastLine = stmtEndLine(block.Stmts[len(block.Stmts)-1])
	}
	fs.emit(ABC(OP_RETURN0, fs.regTop(), 0, 0, 0), lastLine)
	// LastLine stays 0 for the main chunk (set at proto init).
	// Lua 5.4 always reports lastlinedefined=0 for the top-level function.
	// closeLine drives the "no visible label" (unresolved goto) error, which
	// reference Lua reports at ls->lastline = the last token consumed. For a
	// chunk ending in a label, that is the label's own line, not the
	// next-token line stored in LabelStmt.EndLine.
	closeLine := lastLine
	if block != nil && len(block.Stmts) > 0 {
		closeLine = stmtCloseLine(block.Stmts[len(block.Stmts)-1])
	}
	fs.closeLine = closeLine

	c.leaveScope(lastLine)

	return c.closeFuncState()
}

// ---------------------------------------------------------------------------
// Block and statement compilation
// ---------------------------------------------------------------------------

// compileBlock compiles all statements in a block, releasing temporaries after each.
func (c *compiler) compileBlock(block *ast.Block) {
	c.compileBlockWith(block, true, 0)
}

// compileBlockWith compiles a block. When labelEndOpt is true, labels at
// the end of the block are treated as if preceding locals are out of scope
// (Lua 5.4 §3.3.4). This must be false for repeat-until bodies, where the
// until condition can still reference body locals.
//
// blockAfterLine is the line of whatever follows this block (e.g., the
// until keyword for repeat blocks, or the end keyword's line). When > 0,
// it is used as the fallback error line for labels at the end of the block.
func (c *compiler) compileBlockWith(block *ast.Block, labelEndOpt bool, blockAfterLine int) {
	if block == nil {
		return
	}
	stmts := block.Stmts
	for i := 0; i < len(stmts); i++ {
		// Stop at the first compile error, like reference Lua's longjmp on
		// luaX_syntaxerror. c.error only records the first error and is
		// otherwise a no-op, so without this the compiler keeps walking every
		// remaining statement after (e.g.) a "too many local variables" error —
		// with per-statement work that is O(active locals), that is O(n^2) over
		// a large chunk, a compile-time DoS via load() of untrusted source.
		if c.err != nil {
			return
		}
		stmt := stmts[i]
		// When compiling a label, tell it whether it's at the end of
		// the block (followed only by other labels). Lua 5.4 treats
		// such labels as if locals declared before them are already
		// out of scope, allowing goto to jump over those locals.
		if _, ok := stmt.(*ast.LabelStmt); ok {
			// Collect the entire run of consecutive no-op statements that
			// Lua's labelstat() consumes in a single call. Its
			// `while (token == ';' || token == TK_DBCOLON) statement(ls)`
			// loop swallows trailing empty statements (';') AND following
			// labels before the current label is registered, recursing for
			// each nested label. The net effect is that all labels in the
			// run are registered in reverse order, which matters both for
			// the "jumps into scope" error line and for duplicate-label
			// detection (the later label is registered first, so the error
			// references the later label's line).
			runEnd := i + 1
			for runEnd < len(stmts) {
				switch stmts[runEnd].(type) {
				case *ast.LabelStmt, *ast.EmptyStmt:
					runEnd++
					continue
				}
				break
			}
			// Determine the line prefix for a "jumps into the scope" error.
			// Reference Lua raises this error in solvegotos(), which runs at
			// leaveblock — i.e. AFTER the whole block has been parsed — using
			// ls->lastline (the line of the block's final token), NOT the line
			// of the statement immediately following the label.
			//
			//   - Ordinary blocks (do/while/for/if/function/chunk): lastline is
			//     the end line of the block's last statement (statlist stops
			//     before the closing 'end'/EOF).
			//   - repeat-until bodies (labelEndOpt == false): the body's locals
			//     remain visible in the until condition, so leaveblock runs
			//     only after the condition is parsed; lastline is the condition
			//     line (already passed in as blockAfterLine).
			//
			// Three cases by where leaveblock runs relative to the closing
			// token (which sets ls->lastline):
			//   - repeat-until body (labelEndOpt == false): after 'until cond'
			//     -> the condition line, passed in as blockAfterLine.
			//   - function body (labelEndOpt == true, blockAfterLine != 0):
			//     close_func runs leaveblock AFTER the closing 'end' is
			//     consumed -> the 'end' line, passed in as fe.EndLine.
			//   - do/while/for/if body or main chunk (labelEndOpt == true,
			//     blockAfterLine == 0): leaveblock runs before the closing
			//     'end'/EOF -> the block's last statement line.
			var afterLine int
			if !labelEndOpt || blockAfterLine != 0 {
				afterLine = blockAfterLine
			} else {
				afterLine = blockLastStmtLine(stmts)
			}
			if afterLine == 0 {
				afterLine = c.endLine
			}

			// runLastLabelLine is the source line of the LAST label in this
			// consecutive run. Lua's labelstat() consumes the whole run before
			// reporting a duplicate, so ls->lastline (the duplicate-error
			// position) is the run's final label line, regardless of which
			// label in the run is the duplicate.
			runLastLabelLine := 0
			for j := runEnd - 1; j >= i; j-- {
				if lbl, ok := stmts[j].(*ast.LabelStmt); ok {
					runLastLabelLine = lbl.P.Line
					break
				}
			}

			// Process labels in reverse order to match lua5.4's recursive
			// behavior, skipping any empty statements interleaved in the run.
			for j := runEnd - 1; j >= i; j-- {
				lbl, ok := stmts[j].(*ast.LabelStmt)
				if !ok {
					continue // empty statement (';') — no-op
				}
				atEnd := labelEndOpt && labelAtBlockEnd(stmts, j)
				c.compileLabelStmt(lbl, atEnd, afterLine, runLastLabelLine)
			}

			// A block-exit OP_CLOSE after the run follows its last '::'.
			c.fs.blockLastLine = runLastLabelLine
			// Skip past the entire run (loop will increment i).
			i = runEnd - 1
			continue
		} else if ls, ok := stmt.(*ast.LocalStmt); ok {
			// Pass next-statement info for accurate "too many locals" error messages.
			nextLine, nextNear := c.nextStmtInfo(stmts, i, blockAfterLine)
			c.compileLocalStmtWithNext(ls, nextLine, nextNear)
		} else {
			c.compileStmt(stmt)
		}
		// Record this statement's AST end line so a block-exit OP_CLOSE can be
		// attributed to the block's last statement (reference Lua ls->lastline).
		c.fs.blockLastLine = stmtEndLine(stmt)
		// After each statement, release temporary registers while
		// preserving all registers occupied by active locals.
		// We use regTop() instead of nActVar because locals may not
		// occupy contiguous registers starting from R(0) — condition
		// temporaries (e.g., while/for loop conditions) can create gaps.
		c.fs.freeReg = c.fs.regTop()
	}
}

// nextStmtInfo returns the line and near-token for the statement following
// stmts[idx], matching Lua 5.4's lookahead behavior for error messages.
func (c *compiler) nextStmtInfo(stmts []ast.Stmt, idx int, blockAfterLine int) (int, string) {
	if idx+1 < len(stmts) {
		next := stmts[idx+1]
		return next.Pos().Line, stmtNearToken(next)
	}
	line := blockAfterLine
	if line == 0 {
		line = c.endLine
	}
	near := "<eof>"
	if blockAfterLine > 0 {
		near = "end"
	}
	return line, near
}

// forBodyNextInfo returns the line and near-token of the token following the
// loop's 'do'. Lua 5.5 checks the per-function MAXVARS limit for a for loop's
// visible/user variables inside forbody's adjustlocalvars, which runs right
// after 'do' is consumed; the reported "near '<token>'" is therefore the first
// token of the body (or 'end' for an empty body) — never the loop keyword.
func (c *compiler) forBodyNextInfo(body *ast.Block, endLine int) (int, string) {
	if body != nil {
		for _, st := range body.Stmts {
			if _, ok := st.(*ast.EmptyStmt); ok {
				continue
			}
			return st.Pos().Line, stmtNearToken(st)
		}
	}
	line := endLine
	if line == 0 {
		line = c.endLine
	}
	return line, "end"
}

// stmtNearToken returns the leading keyword/token for a statement.
func stmtNearToken(s ast.Stmt) string {
	switch s.(type) {
	case *ast.LocalStmt, *ast.LocalFuncStmt:
		return "local"
	case *ast.IfStmt:
		return "if"
	case *ast.WhileStmt:
		return "while"
	case *ast.RepeatStmt:
		return "repeat"
	case *ast.ForNumStmt, *ast.ForInStmt:
		return "for"
	case *ast.DoStmt:
		return "do"
	case *ast.ReturnStmt:
		return "return"
	case *ast.BreakStmt:
		return "break"
	case *ast.GotoStmt:
		return "goto"
	case *ast.LabelStmt:
		return "::"
	case *ast.FuncStmt:
		return "function"
	case *ast.EmptyStmt:
		return ";"
	case *ast.GlobalStmt, *ast.GlobalFuncStmt:
		return "global"
	case *ast.ExprStmt:
		return exprLeadToken(s.(*ast.ExprStmt).Expr)
	case *ast.AssignStmt:
		return exprLeadToken(s.(*ast.AssignStmt).Targets[0])
	default:
		return "<eof>"
	}
}

// exprLeadToken returns the leading token text for an expression.
func exprLeadToken(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.NameExpr:
		return x.Name
	case *ast.ParenExpr:
		return "("
	case *ast.FuncCallExpr:
		// `f(...)`, `t.m(...)`, `t[k](...)` lead with the called expr's token.
		return exprLeadToken(x.Func)
	case *ast.MethodCallExpr:
		// `obj:method(...)` leads with obj's first token.
		return exprLeadToken(x.Object)
	case *ast.FieldExpr:
		return exprLeadToken(x.Table)
	case *ast.IndexExpr:
		return exprLeadToken(x.Table)
	default:
		return "<eof>"
	}
}

// labelAtBlockEnd reports whether the statement at stmts[idx] is a label
// followed only by other labels or semicolons before the block ends.
// Lua 5.4 treats such labels as if locals declared before them are
// already out of scope.
func labelAtBlockEnd(stmts []ast.Stmt, idx int) bool {
	for j := idx + 1; j < len(stmts); j++ {
		switch stmts[j].(type) {
		case *ast.LabelStmt, *ast.EmptyStmt:
			// no-op statements — continue checking
		default:
			return false
		}
	}
	return true
}

// compileStmt dispatches a single statement to its specific compiler method.
func (c *compiler) compileStmt(stmt ast.Stmt) {
	switch s := stmt.(type) {
	case *ast.LocalStmt:
		c.compileLocalStmt(s)
	case *ast.AssignStmt:
		c.compileAssignStmt(s)
	case *ast.ExprStmt:
		c.compileExprStmt(s)
	case *ast.ReturnStmt:
		c.compileReturnStmt(s)
	case *ast.IfStmt:
		c.compileIfStmt(s)
	case *ast.WhileStmt:
		c.compileWhileStmt(s)
	case *ast.RepeatStmt:
		c.compileRepeatStmt(s)
	case *ast.DoStmt:
		c.compileDoStmt(s)
	case *ast.ForNumStmt:
		c.compileForNumStmt(s)
	case *ast.ForInStmt:
		c.compileForInStmt(s)
	case *ast.BreakStmt:
		c.compileBreakStmt(s)
	case *ast.GotoStmt:
		c.compileGotoStmt(s)
	case *ast.LabelStmt:
		c.compileLabelStmt(s, false, c.endLine, s.P.Line)
	case *ast.FuncStmt:
		c.compileFuncStmt(s)
	case *ast.LocalFuncStmt:
		c.compileLocalFuncStmt(s)
	case *ast.GlobalStmt:
		c.compileGlobalStmt(s)
	case *ast.GlobalFuncStmt:
		c.compileGlobalFuncStmt(s)
	case *ast.EmptyStmt:
		// nothing
	default:
		c.error(stmt, "unhandled statement type %T", stmt)
	}
}

// ---------------------------------------------------------------------------
// Local declarations
// ---------------------------------------------------------------------------

// compileLocalStmt compiles "local x, y = a, b" — evaluates RHS into
// consecutive registers, then declares the local variables.
func (c *compiler) compileLocalStmt(s *ast.LocalStmt) {
	c.compileLocalStmtWithNext(s, 0, "")
}

// compileLocalStmtWithNext compiles a local statement with info about the
// next statement, used for "too many locals" error messages to match
// Lua 5.4's lookahead-based line/near reporting.
func (c *compiler) compileLocalStmtWithNext(s *ast.LocalStmt, nextLine int, nextNear string) {
	fs := c.fs
	line := s.P.Line
	nNames := len(s.Names)
	nValues := len(s.Values)

	// Base register — locals will occupy base..base+nNames-1
	base := fs.freeReg

	// Lua 5.5 inlining of `<const>` locals (lparser.c:localstat):
	// when nNames == nValues and the LAST variable is `<const>` and its
	// initializer folds to a compile-time scalar constant (nil/bool/
	// number/string), we skip emitting code for it, do not allocate a
	// register for it, and substitute its value at use-sites.
	//
	// Only the last variable is eligible (matching the reference
	// compiler), and the inlining only applies when there are no
	// adjustments (no missing/extra values).
	inlineLast := false
	var inlineVal Value
	var inlineEffects []ast.Expr
	if nNames == nValues && nNames > 0 {
		lastIdx := nNames - 1
		lastAttrib := ""
		if lastIdx < len(s.Attribs) {
			lastAttrib = s.Attribs[lastIdx]
		}
		// _ENV is the implicit table for global resolution. Reference
		// Lua does inline `local _ENV <const> = K` (and the resulting
		// `name = v` indexes the inlined constant), but plumbing the
		// inlined value through every global access site here would
		// touch many call sites for negligible benefit. We keep _ENV
		// allocated to a register so the existing `lookupLocal(envUpvalueName)`
		// fallback paths continue to work; runtime semantics still
		// match (assigning a global indexes the local _ENV value).
		if lastAttrib == attribConst && s.Names[lastIdx].Name != envUpvalueName {
			if v, effects, ok := c.exp2const(s.Values[lastIdx]); ok {
				inlineLast = true
				inlineVal = v
				inlineEffects = effects
			}
		}
	}

	// Number of variables that actually consume a register (everything
	// except the optionally-inlined trailing var).
	nRegVars := nNames
	if inlineLast {
		nRegVars--
	}

	// Compile all RHS values into base, base+1, ... (skipping the
	// trailing inlined value, which produces no code).
	lastIsMultiRet := false
	if nValues > 0 {
		for i := 0; i < nValues; i++ {
			if inlineLast && i == nValues-1 {
				// Inlined trailing value — no register, and no code beyond
				// the operands an and/or passes over on the way to it.
				c.compileForEffect(inlineEffects)
				continue
			}
			if i == nValues-1 && i < nNames-1 && isMultiRet(s.Values[i]) {
				// Last expression is multi-return, needs to fill remaining slots
				c.compileExprMultiRet(s.Values[i], nNames-i)
				lastIsMultiRet = true
			} else if i < nNames {
				c.compileExprToReg(s.Values[i], base+i)
				// Reset freeReg to only what we've committed
				fs.freeReg = base + i + 1
				if fs.freeReg > fs.maxReg {
					fs.maxReg = fs.freeReg
				}
			} else {
				// More values than names — evaluate for side effects into temp
				tmp := fs.freeReg
				c.compileExprToReg(s.Values[i], tmp)
				fs.freeReg = base + nRegVars // discard temp
			}
		}

		// Fill missing values with nil (but not if last expr was multi-return)
		if nValues < nNames && !lastIsMultiRet {
			// Reference adjust_assign runs once the last value has been read.
			fs.emit(ABC(OP_LOADNIL, base+nValues, nNames-nValues-1, 0, 0), exprEndLine(s.Values[nValues-1]))
		}
	} else {
		// No values — fill all with nil
		fs.emit(ABC(OP_LOADNIL, base, nNames-1, 0, 0), line)
	}

	// Register all local variables. Lua 5.5 checks the MAXVARS limit inside
	// adjustlocalvars (lparser.c), which runs *after* the entire local
	// statement (names + attribs + '=' explist) has been parsed. The reported
	// "near '<token>'" is therefore always the token that follows the whole
	// statement (the parser lookahead) — never the '=' or '<' inside it — and
	// the limit applies to the number of register-occupying locals (a trailing
	// inlined `<const>` compile-time constant consumes no register, matching
	// adjustlocalvars(nvars-1)).
	nearToken := nextNear
	errLine := nextLine
	if nearToken == "" {
		nearToken = "<eof>"
		errLine = line
	}

	fs.freeReg = base + nRegVars
	if fs.freeReg > fs.maxReg {
		fs.maxReg = fs.freeReg
	}
	// Lua 5.5 reserves the registers for the declared locals (adjust_assign /
	// luaK_reserveregs) *before* adjustlocalvars checks MAXVARS. When a single
	// declaration introduces more locals than the register limit (255) allows,
	// the register limit is therefore reported first; only within the register
	// limit does the MAXVARS (200) check apply. Keep this order so the messages
	// match the reference compiler.
	fs.checkRegLimitAt(errLine, nearToken)

	fs.checkVarLimitAt(nRegVars, errLine, nearToken)
	baseIdx := len(fs.locals)
	for i, name := range s.Names {
		attrib := ""
		if i < len(s.Attribs) {
			attrib = s.Attribs[i]
		}
		isInlined := inlineLast && i == nNames-1
		reg := base + i
		if isInlined {
			reg = -1
		}
		fs.addLocal(localVar{
			name:      name.Name,
			reg:       reg,
			startPC:   -1,
			attrib:    attrib,
			inlined:   isInlined,
			inlineVal: inlineValIf(isInlined, inlineVal),
		})
	}

	// Activate all locals at the current PC
	for i := 0; i < nNames; i++ {
		fs.locals[baseIdx+i].startPC = fs.pc()
	}

	// Emit OP_TBC for <close> variables. Reference checktoclose emits it
	// after the whole explist has been parsed, so it carries the line of
	// the statement's last token, not the line of 'local'.
	tbcLine := line
	if nValues > 0 {
		if end := s.Values[nValues-1].End().Line; end > 0 {
			tbcLine = end
		}
	}
	for i := 0; i < nNames; i++ {
		if fs.locals[baseIdx+i].attrib == attribClose {
			fs.emit(ABC(OP_TBC, base+i, 0, 0, 0), tbcLine)
		}
	}
}

// inlineValIf returns v when cond is true, otherwise the zero Value.
// Used purely as a struct-literal helper to keep the inlined-local
// declaration site compact.
func inlineValIf(cond bool, v Value) Value {
	if cond {
		return v
	}
	return Value{}
}

// ---------------------------------------------------------------------------
// Assignment
// ---------------------------------------------------------------------------

// compileAssignStmt compiles "a, b = x, y". For single assignments it
// optimizes directly; for multi-assign it evaluates all RHS into temps first.
func (c *compiler) compileAssignStmt(s *ast.AssignStmt) {
	fs := c.fs
	line := s.P.Line
	nTargets := len(s.Targets)
	nValues := len(s.Values)

	// For single assignment with single value, optimize
	if nTargets == 1 && nValues == 1 {
		c.compileSingleAssign(s.Targets[0], s.Values[0])
		return
	}

	// General case: evaluate all values into temp regs, then assign.
	//
	// LHS table/key sub-expressions of indexed targets are resolved before the
	// RHS. A bare-local table/key operand uses its live register directly
	// (matching reference Lua), EXCEPT when a later target reassigns that local
	// — then it is snapshotted into a temp to preserve its original value
	// (reference's check_conflict). Example: i, a[i], a = j, i, i  — a[i]'s
	// table 'a' is reassigned by the third target, so it must use a snapshot of
	// the original 'a'.

	// Phase 0: Pre-register upvalues referenced by LHS targets in
	// left-to-right order. This ensures upvalue indices match Lua 5.4's
	// source order, where targets are processed before RHS values.
	for i := 0; i < nTargets; i++ {
		c.preRegisterUpvalues(fs, s.Targets[i])
	}

	// assignedReg[i] is the local register a bare-local target reassigns, or -1.
	// Used to detect check_conflict-style conflicts with earlier indexed
	// targets' live local table/key operands.
	assignedReg := make([]int, nTargets)
	for i := 0; i < nTargets; i++ {
		assignedReg[i] = -1
		if ne, ok := s.Targets[i].(*ast.NameExpr); ok {
			if _, inlined := lookupInlinedAny(fs, ne.Name); !inlined {
				if reg, ok := fs.lookupLocal(ne.Name); ok {
					assignedReg[i] = reg
				}
			}
		}
	}
	conflictsLaterThan := func(after, reg int) bool {
		for j := after + 1; j < nTargets; j++ {
			if assignedReg[j] == reg {
				return true
			}
		}
		return false
	}

	// A bare global name is sugar for _ENV[name], so a global target also
	// conflicts with a later target that rebinds _ENV itself: the stores run
	// right-to-left, so _ENV would already hold the new environment by the
	// time the global is stored. Reference Lua sees this through the table
	// operand of the indexed target (an upvalue for a global, a register for
	// a local _ENV) and takes a single safe copy of the environment at the
	// point the rebinding target is parsed — after the code for every earlier
	// target's operands, before the code for any later one. pendingGlobals
	// holds the global targets seen since the last such copy.
	//
	// The name test is exact: nothing needs a copy unless some target is
	// literally spelled _ENV, so ordinary statements never resolve a name here.
	envTargeted := false
	for _, target := range s.Targets {
		if ne, ok := target.(*ast.NameExpr); ok && ne.Name == envUpvalueName {
			envTargeted = true
			break
		}
	}
	var pendingGlobals []int
	// pendingUpvals holds, per upvalue index, the targets that store into
	// that upvalue's table at store time (upvalueKstrTarget) since the last
	// copy of it; the same check_conflict rule applies to them.
	var pendingUpvals map[int][]int

	// Phase 1: Resolve LHS indexed targets' table/key operands.
	type precomputedTarget struct {
		tableReg int // reg holding table reference (live local or temp)
		keyReg   int // reg holding key (-1 for field/intKey targets)
		fieldK   int // constant index for field targets (-1 otherwise)
		intKey   int // constant integer key for SETI (-1 if not applicable)
		envSnap  int // reg holding the environment copy a global target stores through (-1: none)
		upval    int // upvalue whose table a store-time target writes through (-1: none)
		upSnap   int // reg holding the copy of that table a later target forced (-1: none)
	}
	precomputed := make([]precomputedTarget, nTargets)
	tempBase := fs.freeReg

	for i := 0; i < nTargets; i++ {
		i := i // capture for the conflict closure below
		conflict := func(reg int) bool { return conflictsLaterThan(i, reg) }
		switch t := s.Targets[i].(type) {
		case *ast.IndexExpr:
			if sk, isStr := t.Key.(*ast.StringExpr); isStr {
				if uvIdx, kIdx, ok := c.upvalueKstrTarget(t.Table, sk.Value); ok {
					precomputed[i] = precomputedTarget{tableReg: -1, keyReg: -1, fieldK: kIdx, intKey: -1, envSnap: -1, upval: uvIdx, upSnap: -1}
					pendingUpvals = addPendingUpval(pendingUpvals, uvIdx, i)
					break
				}
			}
			if uvIdx, ok := c.upvalueTableKeyFirst(t.Table, t.Key); ok {
				kReg := c.indexAssignOperand(t.Key, conflict)
				tReg := c.upvalueAssignOperand(uvIdx, t)
				precomputed[i] = precomputedTarget{tableReg: tReg, keyReg: kReg, fieldK: -1, intKey: -1, envSnap: -1, upval: -1, upSnap: -1}
				break
			}
			tReg := c.indexAssignOperand(t.Table, conflict)
			if n, ok := t.Key.(*ast.NumberExpr); ok && n.Value >= 0 && n.Value <= int64(MaxArgC) {
				precomputed[i] = precomputedTarget{tableReg: tReg, keyReg: -1, fieldK: -1, intKey: int(n.Value), envSnap: -1, upval: -1, upSnap: -1}
			} else {
				kReg := c.indexAssignOperand(t.Key, conflict)
				precomputed[i] = precomputedTarget{tableReg: tReg, keyReg: kReg, fieldK: -1, intKey: -1, envSnap: -1, upval: -1, upSnap: -1}
			}
		case *ast.FieldExpr:
			if uvIdx, kIdx, ok := c.upvalueKstrTarget(t.Table, t.Field); ok {
				precomputed[i] = precomputedTarget{tableReg: -1, keyReg: -1, fieldK: kIdx, intKey: -1, envSnap: -1, upval: uvIdx, upSnap: -1}
				pendingUpvals = addPendingUpval(pendingUpvals, uvIdx, i)
				break
			}
			tReg := c.indexAssignOperand(t.Table, conflict)
			fK := fs.stringConstant(t.Field)
			precomputed[i] = precomputedTarget{tableReg: tReg, keyReg: -1, fieldK: fK, intKey: -1, envSnap: -1, upval: -1, upSnap: -1}
		default:
			precomputed[i] = precomputedTarget{tableReg: -1, keyReg: -1, fieldK: -1, intKey: -1, envSnap: -1, upval: -1, upSnap: -1}
			if ne, ok := s.Targets[i].(*ast.NameExpr); ok {
				c.checkAssignName(ne)
			}
			if ne, ok := s.Targets[i].(*ast.NameExpr); ok && len(pendingUpvals) > 0 {
				// A target rebinding an upvalue whose table earlier targets
				// store through: copy the table aside now, before the value
				// list runs, as reference check_conflict does for VINDEXUP.
				if uvIdx, ok := c.upvalueName(ne); ok && len(pendingUpvals[uvIdx]) > 0 {
					snap := fs.reserveReg()
					fs.emit(ABC(OP_GETUPVAL, snap, uvIdx, 0, 0), ne.P.Line)
					for _, j := range pendingUpvals[uvIdx] {
						precomputed[j].upSnap = snap
					}
					delete(pendingUpvals, uvIdx)
				}
			}
			if ne, ok := s.Targets[i].(*ast.NameExpr); ok && envTargeted {
				switch {
				case c.targetRebindsEnv(ne):
					if len(pendingGlobals) > 0 {
						snap := c.snapshotEnv(ne.P.Line)
						for _, j := range pendingGlobals {
							precomputed[j].envSnap = snap
						}
						pendingGlobals = pendingGlobals[:0]
					}
				case c.isGlobalName(ne.Name):
					pendingGlobals = append(pendingGlobals, i)
				}
			}
		}
	}

	// Phase 2: Evaluate all RHS values into temp registers.
	valBase := fs.freeReg
	// Every target needs a value slot at valBase+i, and the paths below set
	// fs.freeReg directly, so nothing else would catch an overflow: check the
	// whole block up front, as reference Lua's adjust_assign does through
	// luaK_reserveregs/luaK_checkstack.
	fs.checkRegsAt(valBase+nTargets, line)
	lastIsMultiRet := false

	for i := 0; i < nValues; i++ {
		if i == nValues-1 && nValues < nTargets {
			// Last expression, might be multi-return
			if isMultiRet(s.Values[i]) {
				lastIsMultiRet = true
				c.compileExprMultiRet(s.Values[i], nTargets-i)
				// Reserve the result registers (valBase+i .. valBase+nTargets-1).
				// compileExprMultiRet emits the CALL/VARARG but does not bump
				// freeReg, so without this the high-water mark (MaxStack) omits
				// these slots. A store that triggers a metamethod (e.g.
				// __newindex) would then place its call frame on top of the
				// still-pending value registers and clobber them.
				fs.freeReg = valBase + nTargets
				if fs.freeReg > fs.maxReg {
					fs.maxReg = fs.freeReg
				}
			} else {
				reg := valBase + i
				c.compileExprToReg(s.Values[i], reg)
				// Reset freeReg to reclaim temporaries used internally
				fs.freeReg = reg + 1
				if fs.freeReg > fs.maxReg {
					fs.maxReg = fs.freeReg
				}
			}
		} else {
			reg := valBase + i
			c.compileExprToReg(s.Values[i], reg)
			// Reset freeReg to reclaim temporaries used internally
			// (e.g., nested function call arguments). Without this,
			// compileExprMultiRet for the next value would start at
			// an inflated freeReg, leaving stale values in the gap.
			fs.freeReg = reg + 1
			if fs.freeReg > fs.maxReg {
				fs.maxReg = fs.freeReg
			}
		}
	}

	// Reference emits the nil padding and every store after the whole '='
	// explist is parsed, so they all carry ls->lastline = the explist end line
	// (the last value's end), not each target's own line.
	rhsStoreLine := line
	if len(s.Values) > 0 {
		rhsStoreLine = exprEndLine(s.Values[len(s.Values)-1])
	}

	// Fill missing values with nil (but not if last expr was multi-return)
	if nValues < nTargets && !lastIsMultiRet {
		for i := nValues; i < nTargets; i++ {
			reg := valBase + i
			fs.emit(ABC(OP_LOADNIL, reg, 0, 0, 0), rhsStoreLine)
			if reg >= fs.freeReg {
				fs.freeReg = reg + 1
				if fs.freeReg > fs.maxReg {
					fs.maxReg = fs.freeReg
				}
			}
		}
	}

	// Phase 3: Assign from temp value registers to targets using precomputed
	// table/key registers for indexed targets.
	// Lua 5.4 assigns right-to-left so that in `t[1], t[1] = "a", "b"`,
	// t[1] ends up as "a" (the leftmost assignment wins).
	for i := nTargets - 1; i >= 0; i-- {
		pc := precomputed[i]
		if pc.upval >= 0 {
			if pc.upSnap >= 0 {
				fs.emitSetField(pc.upSnap, pc.fieldK, valBase+i, 0, rhsStoreLine)
			} else {
				fs.emitSetTabUp(pc.upval, pc.fieldK, valBase+i, 0, rhsStoreLine)
			}
		} else if pc.tableReg >= 0 {
			storeLine := rhsStoreLine
			if pc.intKey >= 0 {
				fs.emit(ABC(OP_SETI, pc.tableReg, pc.intKey, valBase+i, 0), storeLine)
			} else if pc.keyReg >= 0 {
				fs.emit(ABC(OP_SETTABLE, pc.tableReg, pc.keyReg, valBase+i, 0), storeLine)
			} else if pc.fieldK >= 0 {
				fs.emitSetField(pc.tableReg, pc.fieldK, valBase+i, 0, storeLine)
			}
		} else {
			c.assignToTarget(s.Targets[i], valBase+i, rhsStoreLine, pc.envSnap)
		}
	}

	fs.freeReg = tempBase
}

// compileSingleAssign handles the common case of "x = expr" — assigns to
// a local, upvalue, global, table field, or table index.
func (c *compiler) compileSingleAssign(target ast.Expr, value ast.Expr) {
	fs := c.fs

	switch t := target.(type) {
	case *ast.NameExpr:
		// Inlined `<const>` local in any enclosing scope — error before
		// any other resolution so the message matches a regular const.
		if _, ok := lookupInlinedAny(fs, t.Name); ok {
			c.error(target, errAssignToConst, t.Name)
			return
		}
		// Local?
		if reg, ok := fs.lookupLocal(t.Name); ok {
			if fs.isConst(t.Name) {
				c.error(target, errAssignToConst, t.Name)
				return
			}
			// compileExprToReg handles clobber protection for function/method
			// calls via savedFreeReg — no special-casing needed here.
			c.compileExprToReg(value, reg)
			return
		}
		// Upvalue?
		if idx, ok := c.resolveUpvalue(fs, t.Name); ok {
			_ = idx
			if c.isConstUpvalue(fs, t.Name) {
				c.error(target, errAssignToConst, t.Name)
				return
			}
			tempReg := fs.reserveReg()
			c.compileExprToReg(value, tempReg)
			fs.emit(ABC(OP_SETUPVAL, tempReg, idx, 0, 0), exprEndLine(value))
			fs.freeReg = tempReg
			return
		}
		// Local _ENV: _ENV[name] via SETFIELD on local
		if envReg, ok := fs.lookupLocal(envUpvalueName); ok {
			c.checkGlobalWrite(t.Name, target)
			nameK := fs.stringConstant(t.Name)
			startReg := fs.freeReg
			valC, valK := c.storeValueOperand(value)
			fs.emitSetField(envReg, nameK, valC, valK, exprEndLine(value))
			fs.freeReg = startReg
			return
		}
		// Global: _ENV[name]
		c.checkGlobalWrite(t.Name, target)
		c.compileSetGlobal(t.Name, value)

	case *ast.FieldExpr:
		// Reference Lua references the live register of a bare-local table
		// operand in the store instruction (luaK_indexed does not copy a
		// local), so an RHS reassignment of that local is observed by the
		// store. Mirror that by using the local register directly; otherwise
		// snapshot the operand into a temp before the RHS.
		// The store (SETFIELD/SETTABLE/SETI) is emitted by reference's restassign
		// *after* the '=' explist is parsed, so it carries ls->lastline = the RHS
		// end line — a runtime "index a nil value" on the target reports the RHS
		// line, not the target's line (compileSetGlobal already
		// uses the value line).
		storeLine := exprEndLine(value)
		startReg := fs.freeReg
		if uvIdx, kIdx, ok := c.upvalueKstrTarget(t.Table, t.Field); ok {
			valC, valK := c.storeValueOperand(value)
			fs.emitSetTabUp(uvIdx, kIdx, valC, valK, storeLine)
			fs.freeReg = startReg
			return
		}
		tableReg := c.indexAssignOperand(t.Table, nil)
		valC, valK := c.storeValueOperand(value)
		fieldK := fs.stringConstant(t.Field)
		fs.emitSetField(tableReg, fieldK, valC, valK, storeLine)
		fs.freeReg = startReg

	case *ast.IndexExpr:
		storeLine := exprEndLine(value)
		startReg := fs.freeReg
		if sk, isStr := t.Key.(*ast.StringExpr); isStr {
			if uvIdx, kIdx, ok := c.upvalueKstrTarget(t.Table, sk.Value); ok {
				valC, valK := c.storeValueOperand(value)
				fs.emitSetTabUp(uvIdx, kIdx, valC, valK, storeLine)
				fs.freeReg = startReg
				return
			}
		}
		if uvIdx, ok := c.upvalueTableKeyFirst(t.Table, t.Key); ok {
			keyReg := c.indexAssignOperand(t.Key, nil)
			tableReg := c.upvalueAssignOperand(uvIdx, t)
			valC, valK := c.storeValueOperand(value)
			fs.emit(ABC(OP_SETTABLE, tableReg, keyReg, valC, valK), storeLine)
			fs.freeReg = startReg
			return
		}
		tableReg := c.indexAssignOperand(t.Table, nil)
		if n, ok := t.Key.(*ast.NumberExpr); ok && n.Value >= 0 && n.Value <= int64(MaxArgC) {
			valC, valK := c.storeValueOperand(value)
			fs.emit(ABC(OP_SETI, tableReg, int(n.Value), valC, valK), storeLine)
		} else {
			keyReg := c.indexAssignOperand(t.Key, nil)
			valC, valK := c.storeValueOperand(value)
			fs.emit(ABC(OP_SETTABLE, tableReg, keyReg, valC, valK), storeLine)
		}
		fs.freeReg = startReg

	default:
		c.error(target, "invalid assignment target")
	}
}

// indexAssignOperand returns the register to use for the table or key operand
// of an indexed/field assignment target. If the operand is a bare local
// variable, its live register is returned directly (no copy) — matching
// reference Lua, where the store instruction references the local's register so
// a reassignment of that local while evaluating the RHS is observed by the
// store. Any other operand is compiled into a freshly reserved temp (pinned
// before the RHS, as reference does for non-local operands).
//
// For multiple assignment, conflictsLater reports whether a later target in the
// same statement reassigns the given local register; if so the operand is
// snapshotted into a temp to preserve its original value, mirroring reference
// Lua's check_conflict(). It is nil for single assignment (no conflict
// possible).
func (c *compiler) indexAssignOperand(e ast.Expr, conflictsLater func(reg int) bool) int {
	fs := c.fs
	operand, effects := bareOperand(fs, e)
	if ne, ok := operand.(*ast.NameExpr); ok {
		// Inlined consts are scalar literals, not live locals — fall through
		// to load them into a temp.
		if _, inlined := lookupInlinedAny(fs, ne.Name); !inlined {
			if reg, ok := fs.lookupLocal(ne.Name); ok {
				if conflictsLater == nil || !conflictsLater(reg) {
					c.compileForEffect(effects)
					return reg
				}
			}
		}
	}
	reg := fs.reserveReg()
	c.compileExprToReg(e, reg)
	return reg
}

// maxShortLen is reference Lua's LUAI_MAXSHORTLEN: only strings up to this
// length are short strings, which is what a Kstr key must be.
const maxShortLen = 40

// upvalueName returns the upvalue index of a bare name that resolves to an
// upvalue (not an inlined <const>, a local or a global).
func (c *compiler) upvalueName(ne *ast.NameExpr) (int, bool) {
	fs := c.fs
	if _, inlined := lookupInlinedAny(fs, ne.Name); inlined {
		return 0, false
	}
	if _, local := fs.lookupLocal(ne.Name); local {
		return 0, false
	}
	return c.resolveUpvalue(fs, ne.Name)
}

// upvalueKstrTarget reports whether the assignment target table.key, or
// table["key"], is one reference Lua stores through SETTABUP: the table is a
// bare upvalue name and the key a short string constant whose index fits an
// instruction operand (luaK_indexed makes it VINDEXUP). Such a store reads
// the upvalue when it executes, after the right-hand side, so a value
// expression that reassigns the upvalue redirects the store. It returns the
// upvalue and constant indices.
func (c *compiler) upvalueKstrTarget(table ast.Expr, key string) (uvIdx, kIdx int, ok bool) {
	ne, isName := table.(*ast.NameExpr)
	if !isName || len(key) > maxShortLen {
		return 0, 0, false
	}
	uvIdx, ok = c.upvalueName(ne)
	if !ok {
		return 0, 0, false
	}
	kIdx = c.fs.stringConstant(key)
	if kIdx > MaxArgC {
		return 0, 0, false
	}
	return uvIdx, kIdx, true
}

// addPendingUpval records target i as storing through upvalue uvIdx's table.
func addPendingUpval(pending map[int][]int, uvIdx, i int) map[int][]int {
	if pending == nil {
		pending = make(map[int][]int)
	}
	pending[uvIdx] = append(pending[uvIdx], i)
	return pending
}

// upvalueAssignOperand loads the upvalue table of an indexed assignment
// target t[k] into a fresh temp after its key has been evaluated, as
// reference luaK_indexed does for an upvalue table with a non-constant key
// (see upvalueTableKeyFirst). Like indexAssignOperand for any non-local
// operand, the copy is pinned before the right-hand side runs.
func (c *compiler) upvalueAssignOperand(uvIdx int, t *ast.IndexExpr) int {
	fs := c.fs
	reg := fs.reserveReg()
	fs.emit(ABC(OP_GETUPVAL, reg, uvIdx, 0, 0), suffixLine(t.EndP, t.P))
	return reg
}

// storeValueOperand compiles the value operand of a store instruction
// (SETTABUP/SETTABLE/SETI/SETFIELD), returning the C operand and its k flag.
// Mirrors reference Lua's exp2RK, which luaK_storevar applies to the stored
// value:
//   - a constant scalar (nil/true/false/number/string) whose constant index
//     fits in the C field is referenced from the constant pool (k=1);
//   - a bare local variable is referenced in its live register (no copy),
//     like indexAssignOperand does for the table and key operands — no
//     conflict guard is needed since the value is the last operand evaluated;
//   - anything else is compiled into a freshly reserved temporary.
//
// Float zeros (and NaN) are never routed to the pool from here: addConstant
// dedupes via a Go map whose == collapses 0.0 and -0.0 into one entry, which
// would lose the sign of a folded -0.0 (reference constant folding likewise
// keeps zero results out of the pool).
func (c *compiler) storeValueOperand(value ast.Expr) (int, int) {
	fs := c.fs
	if v, ok := c.tryFoldConstScalar(value); ok {
		safe := true
		if v.Type == ValFloat && (v.FVal == 0 || math.IsNaN(v.FVal)) {
			safe = false
		}
		if safe {
			if v.Type == ValString {
				v = StringValue(c.internString(v.SVal))
			}
			if kIdx := fs.addConstant(v); kIdx <= MaxArgC {
				return kIdx, 1
			}
		}
	}
	return c.indexAssignOperand(value, nil), 0
}

// targetRebindsEnv reports whether an assignment target rebinds the _ENV
// variable itself, as a local or as an upvalue. Rebinding it changes the
// table every bare global name in the same statement stores through.
func (c *compiler) targetRebindsEnv(ne *ast.NameExpr) bool {
	if ne.Name != envUpvalueName {
		return false
	}
	fs := c.fs
	if _, inlined := lookupInlinedAny(fs, ne.Name); inlined {
		return false
	}
	if _, isLocal := fs.lookupLocal(ne.Name); isLocal {
		return true
	}
	_, isUpval := c.resolveUpvalue(fs, ne.Name)
	return isUpval
}

// isGlobalName reports whether a bare name resolves as a global (_ENV[name])
// rather than as an inlined `<const>`, a local, or an upvalue.
func (c *compiler) isGlobalName(name string) bool {
	fs := c.fs
	if _, inlined := lookupInlinedAny(fs, name); inlined {
		return false
	}
	if _, isLocal := fs.lookupLocal(name); isLocal {
		return false
	}
	_, isUpval := c.resolveUpvalue(fs, name)
	return !isUpval
}

// snapshotEnv copies the current environment into a freshly reserved register
// and returns it — the OP_MOVE/OP_GETUPVAL safe copy reference Lua emits when
// an assignment target reads a variable a later target in the same statement
// overwrites.
func (c *compiler) snapshotEnv(line int) int {
	fs := c.fs
	reg := fs.reserveReg()
	if envReg, ok := fs.lookupLocal(envUpvalueName); ok {
		fs.emit(ABC(OP_MOVE, reg, envReg, 0, 0), line)
	} else {
		fs.emit(ABC(OP_GETUPVAL, reg, c.resolveEnv(), 0, 0), line)
	}
	return reg
}

// checkAssignName reports why a name cannot be assigned: a const local,
// upvalue or global, or a global not declared under a 'global' declaration.
// Reference restassign raises these for each target as it is parsed, left to
// right and before the value list, so a multiple assignment checks its name
// targets in that order before any store is emitted (the stores run right to
// left).
func (c *compiler) checkAssignName(t *ast.NameExpr) {
	fs := c.fs
	if _, ok := lookupInlinedAny(fs, t.Name); ok {
		c.error(t, errAssignToConst, t.Name)
	} else if _, ok := fs.lookupLocal(t.Name); ok {
		if fs.isConst(t.Name) {
			c.error(t, errAssignToConst, t.Name)
		}
	} else if _, ok := c.resolveUpvalue(fs, t.Name); ok {
		if c.isConstUpvalue(fs, t.Name) {
			c.error(t, errAssignToConst, t.Name)
		}
	} else {
		c.checkGlobalWrite(t.Name, t)
	}
}

// assignToTarget stores the value in srcReg into an assignment target
// (local, upvalue, global, field, or index). envSnap, when >= 0, is the
// register holding the environment a global target must store through
// (see snapshotEnv); it is -1 for every other target.
func (c *compiler) assignToTarget(target ast.Expr, srcReg int, line int, envSnap int) {
	fs := c.fs

	switch t := target.(type) {
	case *ast.NameExpr:
		// Inlined `<const>` local in any enclosing scope — error first.
		if _, ok := lookupInlinedAny(fs, t.Name); ok {
			c.error(target, errAssignToConst, t.Name)
			return
		}
		if reg, ok := fs.lookupLocal(t.Name); ok {
			if fs.isConst(t.Name) {
				c.error(target, errAssignToConst, t.Name)
				return
			}
			if reg != srcReg {
				fs.emit(ABC(OP_MOVE, reg, srcReg, 0, 0), line)
			}
			return
		}
		if idx, ok := c.resolveUpvalue(fs, t.Name); ok {
			if c.isConstUpvalue(fs, t.Name) {
				c.error(target, errAssignToConst, t.Name)
				return
			}
			fs.emit(ABC(OP_SETUPVAL, srcReg, idx, 0, 0), line)
			return
		}
		// A later target in the same statement rebinds _ENV, so the
		// environment was copied aside before the value list ran: store
		// through the copy.
		if envSnap >= 0 {
			c.checkGlobalWrite(t.Name, target)
			nameK := fs.stringConstant(t.Name)
			fs.emitSetField(envSnap, nameK, srcReg, 0, line)
			return
		}
		// Local _ENV: _ENV[name] via SETFIELD on local
		if envReg, ok := fs.lookupLocal(envUpvalueName); ok {
			c.checkGlobalWrite(t.Name, target)
			nameK := fs.stringConstant(t.Name)
			fs.emitSetField(envReg, nameK, srcReg, 0, line)
			return
		}
		// Global: _ENV[name]
		c.checkGlobalWrite(t.Name, target)
		envUV := c.resolveEnv()
		nameK := fs.stringConstant(t.Name)
		fs.emitSetTabUp(envUV, nameK, srcReg, 0, line)

	case *ast.FieldExpr:
		tableReg := fs.reserveReg()
		c.compileExprToReg(t.Table, tableReg)
		fieldK := fs.stringConstant(t.Field)
		fs.emitSetField(tableReg, fieldK, srcReg, 0, line)
		fs.freeReg = tableReg

	case *ast.IndexExpr:
		tableReg := fs.reserveReg()
		c.compileExprToReg(t.Table, tableReg)
		if n, ok := t.Key.(*ast.NumberExpr); ok && n.Value >= 0 && n.Value <= int64(MaxArgC) {
			fs.emit(ABC(OP_SETI, tableReg, int(n.Value), srcReg, 0), line)
		} else {
			keyReg := fs.reserveReg()
			c.compileExprToReg(t.Key, keyReg)
			fs.emit(ABC(OP_SETTABLE, tableReg, keyReg, srcReg, 0), line)
		}
		fs.freeReg = tableReg

	default:
		c.error(target, "invalid assignment target")
	}
}

// compileSetGlobal compiles _ENV[name] = value.
func (c *compiler) compileSetGlobal(name string, value ast.Expr) {
	fs := c.fs
	nameK := fs.stringConstant(name)
	startReg := fs.freeReg
	valC, valK := c.storeValueOperand(value)
	// In Lua 5.4's one-pass compiler, the store instruction (SETTABUP)
	// gets the parser's current line after the full RHS is parsed. For
	// multi-line expressions, this is the last line of the expression,
	// not the assignment target's line.
	storeLine := exprEndLine(value)
	if envReg, ok := fs.lookupLocal(envUpvalueName); ok {
		fs.emitSetField(envReg, nameK, valC, valK, storeLine)
	} else {
		envUV := c.resolveEnv()
		fs.emitSetTabUp(envUV, nameK, valC, valK, storeLine)
	}
	fs.freeReg = startReg
}

// ---------------------------------------------------------------------------
// Expression statements (function calls)
// ---------------------------------------------------------------------------

// compileExprStmt compiles a bare expression statement (must be a function call).
func (c *compiler) compileExprStmt(s *ast.ExprStmt) {
	fs := c.fs

	switch e := s.Expr.(type) {
	case *ast.FuncCallExpr:
		base := fs.freeReg
		c.compileFuncCall(e, base, 1, e.P.Line) // 1 = discard results (C=1)
	case *ast.MethodCallExpr:
		base := fs.freeReg
		c.compileMethodCall(e, base, 1, e.P.Line) // 1 = discard results
	default:
		c.error(s, "expression statement must be function call")
	}
}

// ---------------------------------------------------------------------------
// Return
// ---------------------------------------------------------------------------

// compileReturnStmt compiles "return expr, ..." — emits RETURN0, RETURN1,
// TAILCALL, or RETURN depending on the number and type of return values.
func (c *compiler) compileReturnStmt(s *ast.ReturnStmt) {
	fs := c.fs
	line := s.P.Line

	if len(s.Values) == 0 {
		fs.emit(ABC(OP_RETURN0, fs.regTop(), 0, 0, 0), line)
		return
	}
	// Reference retstat calls luaK_ret after the explist is parsed, so the
	// return instruction carries the line of the explist's last token.
	line = exprEndLine(s.Values[len(s.Values)-1])

	if len(s.Values) == 1 {
		// Check for tail call — cannot tail-call when there are to-be-closed
		// variables in scope, because they must be closed after the called
		// function returns. Captured upvalues are fine: OP_TAILCALL closes
		// them before entering the new frame.
		//
		// A RETURN of all results follows the TAILCALL. GoLua's VM never gets
		// there, but the reference VM does when the callee is a C function that
		// yields: it has no frame to hand over, so once resumed it returns to
		// the caller.
		if !fs.needsCloseTBC(0) {
			if call, ok := s.Values[0].(*ast.FuncCallExpr); ok {
				base := fs.freeReg
				// Use the call's own line (not the 'return' line) so a runtime
				// call error reports the line of the call, matching reference
				// Lua and golua's non-tail call paths.
				c.compileFuncCall(call, base, 0, call.P.Line) // compile the call
				// Replace the CALL with TAILCALL
				lastPC := fs.pc() - 1
				inst := fs.proto.Code[lastPC]
				if inst.OpCode() == OP_CALL {
					fs.proto.Code[lastPC] = ABC(OP_TAILCALL, inst.A(), inst.B(), 0, 0)
				}
				fs.emit(ABC(OP_RETURN, base, 0, 0, 0), line)
				return
			} else if call, ok := s.Values[0].(*ast.MethodCallExpr); ok {
				base := fs.freeReg
				// Use the call's own line (see the FuncCall case above).
				c.compileMethodCall(call, base, 0, call.P.Line) // compile the method call
				// Replace the CALL with TAILCALL
				lastPC := fs.pc() - 1
				inst := fs.proto.Code[lastPC]
				if inst.OpCode() == OP_CALL {
					fs.proto.Code[lastPC] = ABC(OP_TAILCALL, inst.A(), inst.B(), 0, 0)
				}
				fs.emit(ABC(OP_RETURN, base, 0, 0, 0), line)
				return
			}
		}

		// Check for multi-return expression (vararg, method call)
		if isMultiRet(s.Values[0]) {
			base := fs.freeReg
			c.compileExprMultiRet(s.Values[0], 0)        // 0 = all results
			fs.emit(ABC(OP_RETURN, base, 0, 0, 0), line) // B=0 means return up to top
			return
		}

		reg := fs.freeReg
		c.compileExprToReg(s.Values[0], reg)
		fs.emit(ABC(OP_RETURN1, reg, 0, 0, 0), line)
		return
	}

	// Multiple return values
	base := fs.freeReg
	for i, val := range s.Values {
		if i == len(s.Values)-1 {
			// Last expr might be multi-return
			if isMultiRet(val) {
				c.compileExprMultiRet(val, 0)                // 0 = all results
				fs.emit(ABC(OP_RETURN, base, 0, 0, 0), line) // B=0 means return up to top
				return
			}
		}
		c.compileExprToReg(val, base+i)
		// Reset freeReg to reclaim temporaries (same fix as compileFuncCall)
		fs.freeReg = base + i + 1
		if fs.freeReg > fs.maxReg {
			fs.maxReg = fs.freeReg
		}
	}
	// OP_RETURN's B field holds nret+1; reference luaK_ret rejects nret+1 >
	// MAXARG_B (255) with "too many returns" before the field can overflow.
	if len(s.Values)+1 > MaxArgB {
		c.error(s, "too many returns (limit is %d)", MaxArgB)
	}
	fs.emit(ABC(OP_RETURN, base, len(s.Values)+1, 0, 0), line)
}

// ---------------------------------------------------------------------------
// If/elseif/else
// ---------------------------------------------------------------------------

// compileGotoStmt compiles "goto label". For backward gotos the jump is
// resolved immediately; forward gotos are recorded and patched at the label.
func (c *compiler) compileGotoStmt(s *ast.GotoStmt) {
	fs := c.fs
	line := s.P.Line

	// Check if label already exists (backward goto)
	for _, lbl := range fs.labels {
		if lbl.name == s.Label {
			// Emit the OP_CLOSE now if a captured or to-be-closed local is
			// already known to be in the range being left; otherwise leave a
			// placeholder, because a capture appearing later in the block can
			// still run before this jump (the block is re-entered by another
			// backward jump) and only leaveScope knows.
			level := fs.regBaseForLocals(lbl.nLocals)
			closed := fs.needsClose(lbl.nLocals)
			if closed {
				fs.emit(ABC(OP_CLOSE, level, 0, 0, 0), line)
			}
			jpc := fs.emitJump(line)
			c.patchJumpTo(jpc, lbl.pc)
			c.recordJumpClose(jpc, lbl.pc, lbl.nLocals, level, line, closed)
			return
		}
	}

	// Forward goto — record it, with a dead OP_CLOSE placeholder after the
	// jump (reference Lua's newgotoentry). Both whether the goto closes and
	// the level it closes to are only known once the label is found.
	jpc := fs.emitJump(line)
	hasClose := fs.nActVar > 0
	if hasClose {
		fs.emitClosePlaceholder(line)
	}
	fs.pendGotos = append(fs.pendGotos, pendingGoto{
		name:     s.Label,
		pc:       jpc,
		nLocals:  fs.nActVar,
		line:     line,
		hasClose: hasClose,
	})
}

// compileLabelStmt compiles "::label::" — records the label and resolves
// any pending forward gotos that target it.
//
// When atBlockEnd is true, the label is the last non-label statement in
// its block (Lua 5.4 §3.3.4). In that case, locals declared before the
// label are treated as already out of scope, allowing goto to jump past
// them.
func (c *compiler) compileLabelStmt(s *ast.LabelStmt, atBlockEnd bool, afterLine, runLastLabelLine int) {
	fs := c.fs

	// Check for duplicate label in all visible scopes. Labels are
	// removed from fs.labels when their scope exits, so all entries
	// are from currently active (enclosing) scopes.
	scope := fs.scopes[len(fs.scopes)-1]
	for _, lbl := range fs.labels {
		if lbl.name == s.Name {
			// Lua's checkrepeated() reports the duplicate at ls->lastline,
			// which is the line of the last token consumed when the label was
			// registered. labelstat() consumes an entire consecutive run of
			// labels (and interleaved ';') before any of them is registered, so
			// ls->lastline is the run's FINAL label line — passed in here as
			// runLastLabelLine — regardless of which label in the run is the
			// duplicate. The message references the already-registered
			// duplicate's line (lbl.line).
			//
			// The error position is the max of the run's last label line (this
			// label's run) and the pre-existing duplicate's line (which, for a
			// duplicate registered in an earlier sibling run, may be later).
			errLine := lbl.line
			if runLastLabelLine > errLine {
				errLine = runLastLabelLine
			}
			c.error(errLine, "label '%s' already defined on line %d", s.Name, lbl.line)
			return
		}
	}

	// Determine effective nLocals for this label. If the label is at
	// the end of a block, locals in the current scope are about to go
	// out of scope, so use the enclosing scope's nLocals instead — floored
	// at the scope's loop-header locals (hidden for-state slots and loop
	// variables), which reference Lua declares outside the body block and
	// which remain live across a body-end label.
	labelNLocals := fs.nActVar
	if atBlockEnd {
		labelNLocals = scope.nLocals + scope.headerLocals
	}

	fs.labels = append(fs.labels, labelInfo{
		name:    s.Name,
		pc:      fs.pc(),
		line:    s.P.Line,
		nLocals: labelNLocals,
	})

	// Resolve pending gotos from the current scope level only. Gotos from
	// enclosing scopes cannot jump into this block (Lua 5.4 §3.3.4).
	remaining := fs.pendGotos[:0]
	for i, pg := range fs.pendGotos {
		if i >= scope.firstGoto && pg.name == s.Name {
			// Validate: goto must not jump into scope of a local variable
			if pg.nLocals < labelNLocals {
				// Find the name of the first variable the goto jumps over
				varName := "?"
				baseIdx := len(fs.locals) - (fs.nActVar - pg.nLocals)
				if baseIdx >= 0 && baseIdx < len(fs.locals) {
					varName = fs.locals[baseIdx].name
				}
				c.errorAtLine(afterLine, "<goto %s> at line %d jumps into the scope of '%s'", pg.name, pg.line, varName)
				remaining = append(remaining, pg)
				continue
			}
			// Validate: goto must not jump past a Lua 5.5 global declaration
			// into a non-block-end label (treated like a local declaration).
			if pg.globalBarrier != "" && !atBlockEnd {
				c.errorAtLine(afterLine, "<goto %s> at line %d jumps into the scope of '%s'", pg.name, pg.line, pg.globalBarrier)
				remaining = append(remaining, pg)
				continue
			}
			// Activate the placeholder OP_CLOSE when the goto leaves the scope
			// of a captured or to-be-closed variable — either because a block
			// it escaped had one (needClose, set at that block's exit), or
			// because it drops below the label's level inside this block.
			// The latter only happens for a block-end label, which by
			// definition has no statements after it, so this block's captures
			// are all known (reference Lua decides at leaveblock).
			if pg.hasClose && (pg.needClose || (labelNLocals < pg.nLocals && fs.needsClose(scope.nLocals))) {
				pg.pc = fs.swapInClose(pg.pc, fs.regBaseForLocals(labelNLocals))
			}
			offset := fs.pc() - (pg.pc + 1)
			if offset > MaxSJ || offset < MinSJ {
				c.errorAtLine(afterLine, errControlStructureTooLong)
			} else {
				fs.proto.Code[pg.pc] = fs.proto.Code[pg.pc].SetSJ(offset)
			}
		} else {
			remaining = append(remaining, pg)
		}
	}
	fs.pendGotos = remaining
}

// ---------------------------------------------------------------------------
// Function statements
// ---------------------------------------------------------------------------

// compileFuncStmt compiles "function name(...) ... end" or "function a.b.c(...) ... end".
func (c *compiler) compileFuncStmt(s *ast.FuncStmt) {
	fs := c.fs
	line := s.P.Line

	// Compile the function body
	protoIdx := c.compileFunc(s.Func, line)

	// Create closure in a temp register — emit CLOSURE on the 'end' line
	closureLine := s.Func.EndLine
	if closureLine == 0 {
		closureLine = line
	}
	reg := fs.reserveReg()
	fs.emit(ABx(OP_CLOSURE, reg, protoIdx), closureLine)

	// Assign to the target
	switch name := s.Name.(type) {
	case *ast.NameExpr:
		// Inlined `<const>` local — assignment is an error.
		if _, ok := lookupInlinedAny(fs, name.Name); ok {
			c.error(s.Name, errAssignToConst, name.Name)
			fs.freeReg = reg
			return
		}
		// Simple name: could be local, upvalue, or global
		if localReg, ok := fs.lookupLocal(name.Name); ok {
			if fs.isConst(name.Name) {
				c.error(s.Name, errAssignToConst, name.Name)
				fs.freeReg = reg
				return
			}
			fs.emit(ABC(OP_MOVE, localReg, reg, 0, 0), line)
		} else if uvIdx, ok := c.resolveUpvalue(fs, name.Name); ok {
			if c.isConstUpvalue(fs, name.Name) {
				c.error(s.Name, errAssignToConst, name.Name)
				fs.freeReg = reg
				return
			}
			fs.emit(ABC(OP_SETUPVAL, reg, uvIdx, 0, 0), line)
		} else if envReg, ok := fs.lookupLocal(envUpvalueName); ok {
			c.checkGlobalWrite(name.Name, s.Name)
			nameK := fs.stringConstant(name.Name)
			fs.emitSetField(envReg, nameK, reg, 0, line)
		} else {
			c.checkGlobalWrite(name.Name, s.Name)
			envUV := c.resolveEnv()
			nameK := fs.stringConstant(name.Name)
			fs.emitSetTabUp(envUV, nameK, reg, 0, line)
		}

	case *ast.FieldExpr:
		// Dotted name: a.b.c = function ...
		tableReg := fs.reserveReg()
		c.compileExprToReg(name.Table, tableReg)
		fieldK := fs.stringConstant(name.Field)
		fs.emitSetField(tableReg, fieldK, reg, 0, line)
		fs.freeReg = tableReg
	}

	fs.freeReg = reg
}

// compileLocalFuncStmt compiles "local function name(...) ... end".
// The local is registered before the body so the function can reference itself.
func (c *compiler) compileLocalFuncStmt(s *ast.LocalFuncStmt) {
	fs := c.fs
	line := s.P.Line

	// Register the local first (allows recursion)
	// Use "(" as near token: Lua 5.4 registers the local for f after parsing
	// the opening parenthesis, so the error reports near '(' not near 'f'.
	fs.checkVarLimitAt(1, line, "(")
	localIdx := len(fs.locals)
	reg := fs.freeReg
	fs.addLocal(localVar{
		name:    s.Name.Name,
		reg:     reg,
		startPC: fs.pc(),
	})
	fs.freeReg++
	if fs.freeReg > fs.maxReg {
		fs.maxReg = fs.freeReg
	}
	fs.checkRegLimit()
	_ = localIdx

	protoIdx := c.compileFunc(s.Func, line)
	// Emit CLOSURE on the 'end' line, matching Lua 5.4 which emits CLOSURE
	// after parsing 'end', so ls->lastline is the end keyword's line.
	closureLine := s.Func.EndLine
	if closureLine == 0 {
		closureLine = line
	}
	fs.emit(ABx(OP_CLOSURE, reg, protoIdx), closureLine)
}

// compileGlobalStmt compiles "global name = expr" — assigns to _ENV[name].
// When an initializer is present, emits a runtime check (OP_ERRNNIL) that
// raises an error if the global already has a non-nil value, matching Lua 5.5.
func (c *compiler) compileGlobalStmt(s *ast.GlobalStmt) {
	fs := c.fs
	line := s.P.Line

	ge := &fs.globalEnv

	if s.Star {
		attrib := ""
		if len(s.Attribs) > 0 {
			attrib = s.Attribs[0]
		}
		if attrib == attribClose {
			c.error(s, "global variables cannot be to-be-closed")
			return
		}
		ge.explicit = true
		ge.star = true
		ge.starAttr = attrib
		// A `global *` declaration is scope-creating: a goto cannot jump
		// past it into a non-block-end label (reported as scope of '*').
		c.markGlobalBarrier("*")
		return // global * is a directive, no codegen
	}

	// Validate attributes and mark goto barriers up front, but do NOT yet
	// record the names/declOrder shadowing. Reference Lua activates a global
	// declaration (bumps nactvar) only AFTER its initializer is read, so an
	// initializer like `global a = a` still resolves the RHS 'a' to the
	// enclosing local rather than to the (just-declared) global.
	for _, name := range s.Names {
		c.markGlobalBarrier(name.Name)
	}
	for i := range s.Names {
		attrib := ""
		if i < len(s.Attribs) {
			attrib = s.Attribs[i]
		}
		if attrib == attribClose {
			c.error(s, "global variables cannot be to-be-closed")
			return
		}
	}

	// Initialization: `global a, b, c = e1, e2, ...`. This behaves like a
	// multi-assignment to _ENV[a], _ENV[b], ... — the value list is spread
	// (multi-return last expr) and nil-padded to match the name count, then
	// each global is stored with an OP_ERRNNIL "already defined" check
	// (reference: initglobal/adjust_assign in lparser.c). Compiled BEFORE the
	// declaration is recorded so the RHS sees pre-declaration name resolution.
	if len(s.Values) > 0 {
		c.compileGlobalInit(s.Names, s.Values, line)
	}

	// Now activate the declaration.
	ge.explicit = true
	if ge.names == nil {
		ge.names = make(map[string]string)
	}
	if ge.declOrder == nil {
		ge.declOrder = make(map[string]int)
	}
	for i, name := range s.Names {
		attrib := ""
		if i < len(s.Attribs) {
			attrib = s.Attribs[i]
		}
		ge.names[name.Name] = attrib
		ge.declOrder[name.Name] = len(fs.locals)
	}
}

// compileGlobalInit evaluates a global declaration's initializer list into
// consecutive registers (with multi-return spread and nil padding), then
// stores each value into _ENV[name] guarded by an OP_ERRNNIL check.
func (c *compiler) compileGlobalInit(names []*ast.NameExpr, values []ast.Expr, line int) {
	fs := c.fs
	nNames := len(names)
	nValues := len(values)
	base := fs.freeReg

	// Reference initglobal resolves each name before it reads the values.
	for _, name := range names {
		if !c.checkEnvForGlobal(name.Name, name) {
			return
		}
	}

	lastIsMultiRet := false
	for i := 0; i < nValues; i++ {
		if i == nValues-1 && i < nNames-1 && isMultiRet(values[i]) {
			c.compileExprMultiRet(values[i], nNames-i)
			lastIsMultiRet = true
		} else if i < nNames {
			c.compileExprToReg(values[i], base+i)
			fs.freeReg = base + i + 1
			if fs.freeReg > fs.maxReg {
				fs.maxReg = fs.freeReg
			}
		} else {
			// More values than names — evaluate for side effects, discard.
			tmp := fs.freeReg
			c.compileExprToReg(values[i], tmp)
			fs.freeReg = base + nNames
		}
	}
	if nValues < nNames && !lastIsMultiRet {
		fs.emit(ABC(OP_LOADNIL, base+nValues, nNames-nValues-1, 0, 0), line)
	}
	fs.freeReg = base + nNames
	if fs.freeReg > fs.maxReg {
		fs.maxReg = fs.freeReg
	}
	fs.checkRegLimit()

	// Store each value into _ENV[name] with the "already defined" check.
	// Reference initglobal (lparser.c) recurses over the name list and emits
	// each name's check-and-store on the way out, so the last name is checked
	// and stored first: with `global a, b = 1, 2` where both already exist the
	// error names 'b', and no earlier name has been committed when it fires.
	for i := nNames - 1; i >= 0; i-- {
		name := names[i]
		nameK := fs.stringConstant(name.Name)
		valReg := base + i
		// Reference pops each value as it is stored (storevartop), so the
		// check register sits just above the values still pending.
		fs.freeReg = valReg + 1
		chkReg := fs.reserveReg()
		if envReg, ok := fs.lookupLocal(envUpvalueName); ok {
			fs.emitGetField(chkReg, envReg, nameK, line)
		} else {
			envUV := c.resolveEnv()
			fs.emitGetTabUp(chkReg, envUV, nameK, line)
		}
		bx := nameK + 1
		if nameK >= MaxArgBx {
			bx = 0
		}
		fs.emit(ABx(OP_ERRNNIL, chkReg, bx), line)
		fs.freeReg = valReg + 1 // free the check register
		if envReg, ok := fs.lookupLocal(envUpvalueName); ok {
			fs.emitSetField(envReg, nameK, valReg, 0, line)
		} else {
			envUV := c.resolveEnv()
			fs.emitSetTabUp(envUV, nameK, valReg, 0, line)
		}
	}
	fs.freeReg = base
}

// compileGlobalFuncStmt compiles "global function name(...) ... end".
// Like compileGlobalStmt, emits OP_ERRNNIL to check that the global is not
// already defined before assigning the closure.
func (c *compiler) compileGlobalFuncStmt(s *ast.GlobalFuncStmt) {
	fs := c.fs
	line := s.P.Line

	// Register the function name as a read-write global declaration.
	ge := &fs.globalEnv
	ge.explicit = true
	if ge.names == nil {
		ge.names = make(map[string]string)
	}
	ge.names[s.Name.Name] = ""
	if ge.declOrder == nil {
		ge.declOrder = make(map[string]int)
	}
	ge.declOrder[s.Name.Name] = len(fs.locals)
	// A global function declaration is scope-creating for goto resolution.
	c.markGlobalBarrier(s.Name.Name)

	if !c.checkEnvForGlobal(s.Name.Name, s.Name) {
		return
	}

	protoIdx := c.compileFunc(s.Func, line)
	closureLine := s.Func.EndLine
	if closureLine == 0 {
		closureLine = line
	}
	reg := fs.reserveReg()
	fs.emit(ABx(OP_CLOSURE, reg, protoIdx), closureLine)

	nameK := fs.stringConstant(s.Name.Name)
	// Runtime check: error if _ENV[name] is already non-nil.
	chkReg := fs.reserveReg()
	if envReg, ok := fs.lookupLocal(envUpvalueName); ok {
		fs.emitGetField(chkReg, envReg, nameK, line)
	} else {
		envUV := c.resolveEnv()
		fs.emitGetTabUp(chkReg, envUV, nameK, line)
	}
	bx := nameK + 1
	if nameK >= MaxArgBx {
		bx = 0
	}
	fs.emit(ABx(OP_ERRNNIL, chkReg, bx), line)
	fs.freeReg = reg + 1 // free the check register
	if envReg, ok := fs.lookupLocal(envUpvalueName); ok {
		fs.emitSetField(envReg, nameK, reg, 0, line)
	} else {
		envUV := c.resolveEnv()
		fs.emitSetTabUp(envUV, nameK, reg, 0, line)
	}

	fs.freeReg = reg
}

// ---------------------------------------------------------------------------
// Function compilation (body)
// ---------------------------------------------------------------------------

// compileFunc compiles a function body (shared by function expressions,
// function statements, and local function statements). Returns the child
// proto index for use with OP_CLOSURE.
func (c *compiler) compileFunc(fe *ast.FuncExpr, line int) int {
	parentFS := c.fs

	// OP_CLOSURE holds the index in Bx. Reference addprototype raises this from
	// luaM_growvector before parsing the body, not as a syntax error, so it
	// carries no "source:line:" prefix.
	if len(parentFS.proto.Protos) >= MaxArgBx {
		if c.err == nil {
			c.err = &token.PosError{
				Pos:  fe.P,
				Msg:  fmt.Sprintf("too many functions (limit is %d)", MaxArgBx),
				Bare: true,
			}
		}
		return 0
	}

	source := parentFS.proto.Source
	fs := c.newFuncState(source, parentFS)
	fs.maxReg = 2

	fs.proto.LineDef = fe.P.Line
	fs.proto.NumParams = len(fe.Params)
	fs.proto.IsVarArg = fe.VarArg

	// _ENV is NOT unconditionally captured. It will be resolved lazily
	// by resolveEnv() only when the function body actually references a
	// global variable. This avoids inflating nups for functions that don't
	// use globals, matching reference Lua 5.4 behavior.

	fs.enterScope(false)

	// Parameters are local variables.
	// Register all params first, then check the limit with near ')' to
	// match Lua 5.4 which checks after consuming the closing parenthesis.
	for _, param := range fe.Params {
		reg := fs.freeReg
		fs.addLocal(localVar{
			name:    param.Name,
			reg:     reg,
			startPC: 0,
		})
		fs.freeReg++
		if fs.freeReg > fs.maxReg {
			fs.maxReg = fs.freeReg
		}
	}
	fs.checkVarLimitAt(0, fe.P.Line, ")")
	fs.checkRegLimit()

	// Vararg prep — use the first body line (not the definition line)
	// to match Lua 5.4, which assigns VARARGPREP to the first line of
	// the function body so it doesn't appear in activelines for the
	// definition line.
	if fe.VarArg {
		varargLine := line
		if fe.Body != nil && len(fe.Body.Stmts) > 0 {
			varargLine = fe.Body.Stmts[0].Pos().Line
		}
		fs.emit(ABC(OP_VARARGPREP, fs.proto.NumParams, 0, 0, 0), varargLine)

		// Lua 5.5: a "..." in the parameter list reserves a register at
		// index NumParams for the vararg table local. A named vararg
		// ("... name") materializes a real table there during call setup;
		// a plain "..." reserves a hidden slot holding nil, named
		// "(vararg table)", so debug.getlocal numbering shifts to match
		// reference Lua 5.5. (The main chunk is vararg but has no parlist,
		// so it does not reserve this slot.)
		//
		// The slot's StartPC is the pc *after* VARARGPREP (reference
		// registers it via adjustlocalvars once VARARGPREP is emitted), so
		// the static-function form debug.getlocal(f, NumParams+1) — which
		// probes pc=0 — does not see it; only fixed params are active there.
		reg := fs.freeReg
		name := "(vararg table)"
		attrib := ""
		if fe.VarArgName != "" {
			name = fe.VarArgName
			attrib = attribConst
			fs.proto.HasNamedVarArg = true
			fs.proto.VarArgReg = reg
		}
		fs.addLocal(localVar{
			name:    name,
			reg:     reg,
			startPC: len(fs.proto.Code),
			attrib:  attrib,
		})
		fs.freeReg++
		if fs.freeReg > fs.maxReg {
			fs.maxReg = fs.freeReg
		}
		fs.proto.HasVarArgSlot = true
	}

	c.compileBlockWith(fe.Body, true, fe.EndLine)

	// Ensure function ends with a return.
	// Use the 'end' keyword line if available (matches Lua 5.4 for __close errors).
	lastLine := line
	if fe.EndLine > 0 {
		lastLine = fe.EndLine
	} else if fe.Body != nil && len(fe.Body.Stmts) > 0 {
		lastLine = fe.Body.Stmts[len(fe.Body.Stmts)-1].Pos().Line
	}
	fs.proto.LastLine = lastLine

	// The code always ends in this return, even after an explicit one: that one
	// may sit in a branch another path jumps past, and nothing else stops the
	// reference VM at the end of the code.
	fs.emit(ABC(OP_RETURN0, fs.regTop(), 0, 0, 0), lastLine)

	fs.closeLine = lastLine
	c.leaveScope(lastLine)

	proto := c.closeFuncState()
	return parentFS.addProto(proto)
}
