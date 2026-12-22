package compiler

import (
	"fmt"
	"math/bits"
	"sort"
	"strings"

	"github.com/iceisfun/golua/v2/ast"
)

// Local-variable attribute values. These mirror the strings carried in
// ast.LocalStmt.Attribs (produced by the parser from `<const>` / `<close>`).
const (
	attribNone  = ""      // a plain local with no attribute
	attribConst = "const" // `<const>`: read-only local
	attribClose = "close" // `<close>`: to-be-closed local
)

// envUpvalueName is the implicit upvalue holding the global environment (_ENV).
const envUpvalueName = "_ENV"

// forStateVarName is the debug name given to the hidden control registers of a
// for loop (the internal state/limit/step slots, not user-visible variables).
const forStateVarName = "(for state)"

// Repeated compiler diagnostics.
const (
	errControlStructureTooLong = "control structure too long"
	errAssignToConst           = "attempt to assign to const variable '%s'"
	errVarNotDeclared          = "variable '%s' not declared"
	errEnvIsGlobal             = "_ENV is global when accessing variable '%s'"
)

// shortSrc returns a display-friendly source name, matching Lua 5.4's luaO_chunkid.
func shortSrc(source string) string {
	if len(source) == 0 {
		return "[string \"?\"]"
	}
	switch source[0] {
	case '=':
		s := source[1:]
		if len(s) > 59 {
			s = s[:59]
		}
		return s
	case '@':
		s := source[1:]
		if len(s) >= 60 {
			s = "..." + s[len(s)-56:]
		}
		return s
	default:
		s := source
		truncated := false
		// Null byte truncates the name, matching Lua 5.4's C string behavior
		// where the null byte naturally terminates the C string. This is not
		// treated as "truncation" for the purposes of adding "..." suffix.
		if idx := strings.IndexByte(s, '\x00'); idx >= 0 {
			s = s[:idx]
		}
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[:idx]
			truncated = true
		}
		if len(s) >= 45 {
			s = s[:45]
			truncated = true
		}
		if truncated {
			return "[string \"" + s + "...\"]"
		}
		return "[string \"" + s + "\"]"
	}
}

// ---------------------------------------------------------------------------
// Public API
// ---------------------------------------------------------------------------

// Compile transforms a parsed AST block into a top-level function prototype.
// The source parameter names the chunk for error messages and debug info.
// The returned [Proto] represents a vararg function with a single upvalue (_ENV)
// that, when executed, runs the chunk's statements.
//
// Compile may return an error for programs that exceed compiler limits
// (register count, local variable count, upvalue count) or contain
// unresolved goto labels.
func Compile(source string, block *ast.Block, opts ...CompileOption) (*Proto, error) {
	cfg := compileConfig{}
	for _, o := range opts {
		o(&cfg)
	}
	endLine := block.EndLine
	if endLine == 0 {
		endLine = blockMaxLine(block)
	}
	c := &compiler{limits: cfg.limits.effective(), stringPool: make(map[string]string), endLine: endLine, foldMemo: make(map[ast.Expr]foldResult), shapeMemo: make(map[*ast.BinopExpr]exprShape)}
	p := c.compileChunk(source, block)
	if c.err != nil {
		return nil, c.err
	}
	return p, nil
}

// ---------------------------------------------------------------------------
// exprResult tracks where an expression's value ended up
// ---------------------------------------------------------------------------
// FUTURE:
//
// tree-shake or refactor exprResult if we introduce an IR layer,
// basic-block graph?
//
// exprResult mirrors Lua 5.4’s expdesc model: a compact, single-pass
// lowering descriptor used during AST → bytecode emission.
//
// The structure intentionally overloads `info` and uses raw patch-list
// indices (`t`/`f`) for deferred jump resolution. This keeps emission
// fast and allocation-free, but relies on implicit invariants:
//
//   • The meaning of `info` depends strictly on `kind`.
//   • Only specific kinds may carry pending jump lists.
//   • Jump lists must be fully resolved before final register placement.
//   • Certain kinds (e.g. exprCall/exprVarArg/exprRelocate) require
//     post-processing before being treated as ordinary values.
//
// If the compiler evolves beyond single-pass emission (e.g. introduction
// of an IR layer, basic-block graph, SSA form, or optimization passes),
// this descriptor will likely need to be formalized or replaced with a
// more strongly-typed representation.
//
// Until then, changes to this type should preserve the current lowering
// invariants and be validated against short-circuit, call, and vararg
// edge cases.

// exprKind describes where an expression result resides after compilation.
type exprKind int

const (
	exprReg      exprKind = iota // value is in register info
	exprConst                    // value is constant index info
	exprTrue                     // literal true
	exprFalse                    // literal false
	exprNil                      // literal nil
	exprJump                     // conditional jump — info is index into pending jumps
	exprRelocate                 // instruction needs A set — info is pc
	exprCall                     // function call — info is pc of CALL instruction
	exprVarArg                   // vararg — info is pc of VARARG instruction
)

// String returns the exprKind's name for debugging and error output.
func (k exprKind) String() string {
	switch k {
	case exprReg:
		return "exprReg"
	case exprConst:
		return "exprConst"
	case exprTrue:
		return "exprTrue"
	case exprFalse:
		return "exprFalse"
	case exprNil:
		return "exprNil"
	case exprJump:
		return "exprJump"
	case exprRelocate:
		return "exprRelocate"
	case exprCall:
		return "exprCall"
	case exprVarArg:
		return "exprVarArg"
	default:
		return fmt.Sprintf("exprKind(%d)", int(k))
	}
}

// exprResult tracks where an expression's value ended up after compilation.
type exprResult struct {
	kind exprKind
	info int // meaning depends on kind
	t    int // patch list for jumps-when-true  (-1 = no pending)
	f    int // patch list for jumps-when-false (-1 = no pending)
}

// ---------------------------------------------------------------------------
// funcState — per-function compiler state
// ---------------------------------------------------------------------------

// localVar tracks a local variable during compilation.
type localVar struct {
	name     string
	reg      int
	startPC  int
	attrib   string // "", "const", "close"
	captured bool   // true if captured as an upvalue by an inner closure
	// inlined marks a `<const>` local whose initializer is a compile-time
	// foldable scalar (nil/bool/number/string). Inlined locals consume no
	// register (reg = -1), produce no debug-info entry, and are substituted
	// at use-sites with their constant value (matches Lua 5.5 semantics).
	inlined   bool
	inlineVal Value
	// regLevel is the first register past this local and every active one
	// before it, and regCount how many of them occupy a register. Both are
	// set by addLocal.
	regLevel int
	regCount int
}

// scopeInfo records the state at scope entry for restoration on scope exit.
type scopeInfo struct {
	nLocals        int             // number of locals when scope opened
	baseReg        int             // register base (freeReg) when scope opened — used for OP_CLOSE
	breakJumps     []*pendingClose // break jumps to patch on scope exit
	isLoop         bool            // is this a loop scope?
	firstLabel     int             // index into labels slice
	firstGoto      int             // index into pendGotos slice
	savedGlobalEnv globalEnv

	// headerLocals counts the loop control locals (hidden for-state slots and
	// loop variables) declared in this scope before its body. Reference Lua
	// declares these outside the body block (lparser.c forbody enterblock), so
	// a block-end label in the body must not resolve below them: dropping
	// lower would let a forward goto's OP_CLOSE close the generic-for's
	// to-be-closed slot (or a captured loop variable) mid-iteration.
	headerLocals int
}

// labelInfo records a ::label:: definition for goto resolution.
type labelInfo struct {
	name    string
	pc      int
	line    int
	nLocals int // number of active locals when label was defined
}

// pendingClose records a jump whose target is already known (a break, or a
// backward goto) but whose need for an OP_CLOSE is not. A jump must close
// upvalues when it leaves a block that captures — or marks to-be-closed — one
// of its variables, and that is only settled when the block ends: the capture
// may appear textually after the jump and still execute before it, when a
// backward jump re-runs part of the block. Reference Lua therefore keeps every
// goto pending until leaveblock and decides there from bl->upval.
type pendingClose struct {
	jumpPC    int  // pc of the jump; the dead placeholder sits at jumpPC+1
	targetPC  int  // resolved jump target, or -1 when patched later (breaks)
	nLocals   int  // active locals at the jump, lowered as blocks are left
	dstLocals int  // active locals at the destination label
	level     int  // register level this jump's OP_CLOSE must close down to
	active    bool // OP_CLOSE already swapped in
}

// pendingGoto records a forward goto that hasn't found its label yet.
type pendingGoto struct {
	name    string
	pc      int // jump instruction pc
	nLocals int // number of locals at goto
	line    int
	// hasClose reports whether a dead OP_CLOSE placeholder was emitted right
	// after the jump, ready to be swapped in front of it if the goto turns out
	// to leave the scope of a captured or to-be-closed variable.
	hasClose bool
	// needClose is set when a block this goto escaped had captured or
	// to-be-closed variables (reference Lua's gt->close). The close level is
	// only fixed at the label, from the label's own variable level.
	needClose bool

	// globalBarrier records a Lua 5.5 global declaration (`global x` or
	// `global *`) that appeared after this goto in the same active block.
	// Reference Lua treats global declarations as scope-creating, so a goto
	// cannot jump past one into a non-block-end label. Empty when no barrier;
	// the special value "*" denotes a wildcard `global *` declaration.
	globalBarrier string
	// barrierDepth is the scope nesting depth (len(scopes)) at which the
	// barrier global was declared, used to clear it when that scope exits.
	barrierDepth int
}

// globalEnv tracks Lua 5.5 compile-time global declarations for the
// current scope. Every function starts with an implicit "global *"
// (explicit=false, star=true). Once an explicit global statement appears,
// undeclared names become errors.
type globalEnv struct {
	explicit bool              // any explicit global declaration seen in this scope chain
	names    map[string]string // declared name → attrib ("" or "const")
	star     bool              // wildcard * declared
	starAttr string            // "" (rw) or "const" (ro)

	// declOrder records, for each named `global X` declaration, the number of
	// entries in fs.locals at the moment the declaration was compiled. In
	// reference Lua 5.5 a `global X` declaration is inserted into the active
	// variable list (interleaved with locals) and name resolution scans that
	// list innermost-first, so a `global X` declared after a `local X` shadows
	// the local. golua keeps globals in a separate map; declOrder lets name
	// resolution reproduce that ordering: a local at fs.locals index i is
	// shadowed by a `global X` whose declOrder > i.
	declOrder map[string]int
}

// funcState holds per-function compiler state: the proto being built,
// register allocator, local variables, scopes, and upvalue tracking.
type funcState struct {
	c       *compiler // backpointer to compiler (for limits and error reporting)
	proto   *Proto
	parent  *funcState
	freeReg int
	maxReg  int // high-water mark for register allocation
	nActVar int // number of active local variables, including inlined ones (not a register level: see regTop)

	// closeLine is the line of the last token consumed for this funcState's
	// body — i.e. the 'end' keyword for inner functions, or the line of the
	// last statement for the main chunk. Used as the file:line prefix for
	// post-parse compile errors like unresolved gotos.
	closeLine int

	// blockLastLine is the AST end line of the most recently compiled
	// top-level statement in the current block. It tracks reference Lua's
	// ls->lastline at leaveblock time and is the line a block-exit OP_CLOSE
	// (which fires __close) is attributed to, matching reference diagnostics.
	blockLastLine int

	locals      []localVar
	scopes      []scopeInfo
	labels      []labelInfo
	pendGotos   []pendingGoto
	pendCloses  []*pendingClose
	upvalues    []UpvalDesc
	upvalLookup map[string]int // name → index in upvalues
	constLookup map[Value]int  // deduplication map for constants
	globalEnv   globalEnv      // Lua 5.5 global declaration tracking

	// locRegs holds the register of each proto.Locals entry, index for
	// index, for closeFuncState to order the entries (see addLocVar).
	locRegs []int
}

// ---------------------------------------------------------------------------
// compiler — top-level state
// ---------------------------------------------------------------------------

// compiler is the top-level compilation state, holding the current funcState
// and accumulated error.
type compiler struct {
	fs         *funcState
	err        error
	limits     CompilerLimits
	stringPool map[string]string // intern pool for string constants
	endLine    int               // last line of the source (for compile error messages)
	// foldMemo caches constant-folding results per AST node so a binop/unop
	// subtree is folded at most once. Without it, folding a left-associative
	// chain re-walked the entire left spine at every node (O(n^2) compile time,
	// a source-level DoS).
	foldMemo map[ast.Expr]foldResult
	// shapeMemo caches shapeOf for and/or nodes, for the same reason.
	shapeMemo map[*ast.BinopExpr]exprShape
	// exprDepth counts nested expression compilations, bounding Go recursion
	// on deeply nested expressions (see maxExprDepth).
	exprDepth int
}

// foldResult is a memoized numericValue outcome for one AST node.
type foldResult struct {
	isInt bool
	iv    int64
	fv    float64
	ok    bool
}

// internString returns a string that shares the same backing memory as
// all other identical strings in this compilation unit. This ensures
// that string.format("%p", s) returns the same address for identical
// string constants across different functions.
func (c *compiler) internString(s string) string {
	if interned, ok := c.stringPool[s]; ok {
		return interned
	}
	c.stringPool[s] = s
	return s
}

// error records the first compilation error; subsequent errors are ignored.
func (c *compiler) error(pos interface{}, format string, args ...interface{}) {
	if c.err == nil {
		msg := fmt.Sprintf(format, args...)
		line := 0
		source := ""
		if c.fs != nil {
			source = c.fs.proto.Source
		}
		switch p := pos.(type) {
		case ast.Node:
			if p != nil {
				pp := p.Pos()
				line = pp.Line
				if source == "" && pp.Source != "" {
					source = pp.Source
				}
			}
		case int:
			line = p
		}
		// A limit hit with no node at hand (a jump patched at block end, an
		// upvalue slot) still gets a position: reference raises these as
		// syntax errors at the parser's current line, which the most
		// recently emitted instruction approximates.
		if pos == nil && line == 0 && c.fs != nil {
			line = c.lastEmittedLine()
		}
		if source != "" && line > 0 {
			c.err = fmt.Errorf("%s:%d: %s", shortSrc(source), line, msg)
		} else if source != "" {
			c.err = fmt.Errorf("%s: %s", shortSrc(source), msg)
		} else {
			c.err = fmt.Errorf("%s", msg)
		}
	}
}

// errorAtLine records a compilation error using the given line number for
// the file:line prefix.
func (c *compiler) errorAtLine(line int, format string, args ...interface{}) {
	if c.err == nil {
		msg := fmt.Sprintf(format, args...)
		source := ""
		if c.fs != nil {
			source = c.fs.proto.Source
		}
		if source != "" && line > 0 {
			c.err = fmt.Errorf("%s:%d: %s", shortSrc(source), line, msg)
		} else if source != "" {
			c.err = fmt.Errorf("%s: %s", shortSrc(source), msg)
		} else {
			c.err = fmt.Errorf("%s", msg)
		}
	}
}

// blockMaxLine returns the maximum line number found among the block's
// statements. This is used as a fallback end-line when WithEndLine is not
// provided, so that compiler errors include a source:line prefix.
func blockMaxLine(block *ast.Block) int {
	maxLine := 0
	if block != nil {
		for _, s := range block.Stmts {
			if l := s.Pos().Line; l > maxLine {
				maxLine = l
			}
		}
	}
	return maxLine
}

// blockLastStmtLine returns the source line of the final token of a block's
// last statement, which is the value reference Lua reports (ls->lastline) when
// it raises a "jumps into the scope" error at leaveblock. Returns 0 for an
// empty block.
func blockLastStmtLine(stmts []ast.Stmt) int {
	if len(stmts) == 0 {
		return 0
	}
	return stmtEndLine(stmts[len(stmts)-1])
}

// ---------------------------------------------------------------------------
// Function state helpers
// ---------------------------------------------------------------------------

// newFuncState creates a new funcState for compiling a function body.
func (c *compiler) newFuncState(source string, parent *funcState) *funcState {
	fs := &funcState{
		c: c,
		proto: &Proto{
			Source: source,
		},
		parent:      parent,
		upvalLookup: make(map[string]int),
		constLookup: make(map[Value]int),
	}
	// Inherit the parent's global environment. In Lua 5.5, function bodies
	// do not start fresh — they carry the enclosing scope's global
	// declaration restrictions.
	if parent != nil {
		fs.globalEnv = parent.globalEnv
		if parent.globalEnv.names != nil {
			cp := make(map[string]string, len(parent.globalEnv.names))
			for k, v := range parent.globalEnv.names {
				cp[k] = v
			}
			fs.globalEnv.names = cp
		}
		// declOrder positions index the parent's locals list, which is
		// meaningless in the child. Inherited global declarations precede all
		// of the child's own locals, so map them to -1 ("declared before any
		// local here"). A local the child declares itself (index >= 0) then
		// correctly shadows the inherited global.
		if parent.globalEnv.declOrder != nil {
			cp := make(map[string]int, len(parent.globalEnv.declOrder))
			for k := range parent.globalEnv.declOrder {
				cp[k] = -1
			}
			fs.globalEnv.declOrder = cp
		}
	}
	c.fs = fs
	return fs
}

// closeFuncState finalizes the current function's Proto, checks for
// unresolved gotos, and restores the parent funcState.
func (c *compiler) closeFuncState() *Proto {
	fs := c.fs
	p := fs.proto

	// Check for unresolved gotos (label not visible). Lua reports the line
	// of the 'end' keyword for inner functions, or the line of the last
	// statement for the main chunk — captured in fs.closeLine.
	if len(fs.pendGotos) > 0 {
		errLine := fs.closeLine
		if errLine == 0 {
			errLine = c.endLine
		}
		for _, pg := range fs.pendGotos {
			c.errorAtLine(errLine, "no visible label '%s' for <goto> at line %d", pg.name, pg.line)
		}
	}

	// Close all remaining locals (skip inlined <const>: no debug entry)
	for i := range fs.locals {
		if fs.locals[i].startPC >= 0 && !fs.locals[i].inlined {
			fs.addLocVar(&fs.locals[i], len(p.Code))
		}
	}

	// Entries are added as scopes close, inner scopes first. Reference Lua
	// lists them in activation order, which localName relies on to map the
	// active entries to registers: order by StartPC, and locals activated at
	// the same pc by register. That happens when nothing is emitted between
	// them, as for `local a = 1 do local function f() end end`, whose f
	// is activated before its CLOSURE.
	sort.Stable(locVarOrder{p.Locals, fs.locRegs})

	threadJumps(p.Code)
	finishReturns(p)

	p.MaxStack = fs.maxReg
	p.Upvalues = fs.upvalues
	c.fs = fs.parent
	return p
}

// addLocVar adds the debug entry of lv, live until endPC.
func (fs *funcState) addLocVar(lv *localVar, endPC int) {
	fs.proto.Locals = append(fs.proto.Locals, LocalVar{
		Name:    lv.name,
		StartPC: lv.startPC,
		EndPC:   endPC,
	})
	fs.locRegs = append(fs.locRegs, lv.reg)
}

// locVarOrder sorts debug entries by StartPC, then by register.
type locVarOrder struct {
	vars []LocalVar
	regs []int
}

func (o locVarOrder) Len() int { return len(o.vars) }

func (o locVarOrder) Less(i, j int) bool {
	if o.vars[i].StartPC != o.vars[j].StartPC {
		return o.vars[i].StartPC < o.vars[j].StartPC
	}
	return o.regs[i] < o.regs[j]
}

func (o locVarOrder) Swap(i, j int) {
	o.vars[i], o.vars[j] = o.vars[j], o.vars[i]
	o.regs[i], o.regs[j] = o.regs[j], o.regs[i]
}

// addLocal appends lv to the active locals. It is the only place a local is
// added, so that the register level and register count recorded in each entry
// always describe the list up to and including it.
func (fs *funcState) addLocal(lv localVar) {
	if n := len(fs.locals); n > 0 {
		prev := &fs.locals[n-1]
		lv.regLevel, lv.regCount = prev.regLevel, prev.regCount
	}
	if !lv.inlined {
		lv.regCount++
		if top := lv.reg + 1; top > lv.regLevel {
			lv.regLevel = top
		}
	}
	fs.locals = append(fs.locals, lv)
	fs.nActVar++
}

// regBaseForLocals returns the first register past the first n active locals.
// This is the correct register operand for OP_CLOSE when closing down to
// n active locals, accounting for register gaps caused by temporaries.
func (fs *funcState) regBaseForLocals(n int) int {
	if n > len(fs.locals) {
		n = len(fs.locals)
	}
	if n <= 0 {
		return 0
	}
	return fs.locals[n-1].regLevel
}

// regTop returns the first register past all active local variables, like
// reference luaY_nvarstack. A register below it belongs to (or sits under) a
// live local and must not be reused as scratch space.
//
// Always compare registers with regTop, never with nActVar: nActVar counts
// variables, including inlined <const> locals that have no register, and
// locals can also sit above condition temporaries, so it can be off in either
// direction.
func (fs *funcState) regTop() int {
	return fs.regBaseForLocals(len(fs.locals))
}

// numRegLocals returns the number of active locals that occupy a register,
// leaving out inlined <const> locals.
func (fs *funcState) numRegLocals() int {
	if n := len(fs.locals); n > 0 {
		return fs.locals[n-1].regCount
	}
	return 0
}

// reserveReg allocates the next free register and returns its index.
func (fs *funcState) reserveReg() int {
	r := fs.freeReg
	fs.freeReg++
	if fs.freeReg > fs.maxReg {
		fs.maxReg = fs.freeReg
	}
	if fs.freeReg > fs.c.limits.MaxRegs {
		fs.c.error(nil, "too many registers (limit is %d)", fs.c.limits.MaxRegs)
	}
	return r
}

// maxToStore computes the dynamic SETLIST flush threshold for table
// constructors based on the number of free registers. This follows the
// Lua 5.5 algorithm (lparser.c maxtostore) which replaces the fixed 50
// (LFIELDS_PER_FLUSH) to allow deeper constructor nesting.
func (fs *funcState) maxToStore() int {
	numFree := fs.c.limits.MaxRegs - fs.freeReg
	if numFree >= 160 {
		return numFree / 5
	}
	if numFree >= 80 {
		return 10
	}
	return 1
}

// emit appends an instruction to the current proto and returns its pc.
func (fs *funcState) emit(inst Instruction, line int) int {
	pc := len(fs.proto.Code)
	fs.proto.Code = append(fs.proto.Code, inst)
	fs.proto.Lines = append(fs.proto.Lines, line)
	return pc
}

// pc returns the next instruction index (i.e. the current code length).
func (fs *funcState) pc() int {
	return len(fs.proto.Code)
}

// fixLineAt changes the line number of the instruction at the given PC.
func (fs *funcState) fixLineAt(pc int, line int) {
	if pc >= 0 && pc < len(fs.proto.Lines) {
		fs.proto.Lines[pc] = line
	}
}

// isDischargeOp returns true if the opcode is a "discharge" instruction —
// one that loads a value into a register from a table, upvalue, or constant.
// In Lua 5.4's one-pass compiler, these instructions are emitted when an
// expression is "discharged" to a register, and they receive the current
// parser line (which may differ from the expression's source line).
func isDischargeOp(op OpCode) bool {
	switch op {
	case OP_GETI, OP_GETTABLE, OP_GETFIELD, OP_GETTABUP, OP_GETUPVAL,
		OP_LOADI, OP_LOADF, OP_LOADK, OP_LOADKX, OP_LOADNIL,
		OP_LOADTRUE, OP_LOADFALSE, OP_LFALSESKIP,
		OP_MOVE, OP_NEWTABLE:
		return true
	}
	return false
}

// lastEmittedLine returns the line number of the most recently emitted instruction.
func (c *compiler) lastEmittedLine() int {
	lines := c.fs.proto.Lines
	if len(lines) > 0 {
		return lines[len(lines)-1]
	}
	return 0
}

// fixDischargedLine adjusts the line of the last emitted instruction to
// match what Lua 5.4's one-pass compiler produces. In reference Lua,
// "discharge" instructions (GETI, GETUPVAL, LOADK, etc.) are emitted
// when an expression is materialized to a register, using the parser's
// current line — which for the left operand of a binary operator is the
// operator's line, not the operand's source line. This method replicates
// that behavior for golua's AST-based compiler.
//
// The boolean outcomes of an expression are loaded in the same way, so the
// instructions compileLogical ends with are all moved, and with them the load
// of the last operand in front of them. That load stays where it is if it was
// emitted before the operator was read (see earlyLoadLine). expr is the
// expression the instructions belong to.
func (c *compiler) fixDischargedLine(expr ast.Expr, line int) {
	fs := c.fs
	code := fs.proto.Code
	pc := fs.pc() - 1
	if pc >= 1 && code[pc].OpCode() == OP_LOADTRUE && code[pc-1].OpCode() == OP_LFALSESKIP {
		fs.fixLineAt(pc, line)
		fs.fixLineAt(pc-1, line)
		pc -= 2
		if pc < 0 || code[pc].OpCode() != OP_JMP || code[pc].SJ() != 2 {
			return // the last operand is a comparison
		}
		fs.fixLineAt(pc, line)
		pc--
	}
	extra := pc >= 1 && code[pc].OpCode() == OP_EXTRAARG
	if extra {
		pc--
	}
	if pc < 0 {
		return
	}
	if isDischargeOp(code[pc].OpCode()) && c.earlyLoadLine(expr) == 0 {
		fs.fixLineAt(pc, line)
		if extra {
			fs.fixLineAt(pc+1, line)
		}
	}
}

// loadConstant emits OP_LOADK or OP_LOADKX depending on the constant index size.
func (fs *funcState) loadConstant(reg int, kIdx int, line int) {
	if kIdx <= MaxArgBx {
		fs.emit(ABx(OP_LOADK, reg, kIdx), line)
	} else {
		fs.emit(ABx(OP_LOADKX, reg, 0), line)
		fs.emit(Ax(OP_EXTRAARG, kIdx), line)
	}
}

// fieldKey reports whether constant kIdx can be the key operand of a field
// instruction (OP_GETFIELD, OP_SETTABUP, OP_SELF, ...): its index must fit the
// 8-bit field and it must be a short string. GoLua's VM takes a string of any
// length there, but the reference VM looks the key up by identity, which only
// holds for the short strings it interns (lcode.c isKstr).
func (fs *funcState) fieldKey(kIdx int) bool {
	return kIdx <= MaxArgC && len(fs.proto.Constants[kIdx].SVal) <= maxShortLen
}

// emitGetTabUp emits OP_GETTABUP or, when kIdx is no fieldKey, a fallback
// sequence (GETUPVAL + LOADK/LOADKX + GETTABLE).
func (fs *funcState) emitGetTabUp(reg, upIdx, kIdx int, line int) {
	if fs.fieldKey(kIdx) {
		fs.emit(ABC(OP_GETTABUP, reg, upIdx, kIdx, 0), line)
		return
	}
	saved := fs.freeReg
	tmpEnv := fs.reserveReg()
	tmpKey := fs.reserveReg()
	fs.emit(ABC(OP_GETUPVAL, tmpEnv, upIdx, 0, 0), line)
	fs.loadConstant(tmpKey, kIdx, line)
	fs.emit(ABC(OP_GETTABLE, reg, tmpEnv, tmpKey, 0), line)
	fs.freeReg = saved
}

// emitGetField emits OP_GETFIELD or, when kIdx is no fieldKey, a fallback
// sequence (LOADK/LOADKX + GETTABLE).
func (fs *funcState) emitGetField(reg, tableReg, kIdx int, line int) {
	if fs.fieldKey(kIdx) {
		fs.emit(ABC(OP_GETFIELD, reg, tableReg, kIdx, 0), line)
		return
	}
	saved := fs.freeReg
	tmpKey := fs.reserveReg()
	fs.loadConstant(tmpKey, kIdx, line)
	fs.emit(ABC(OP_GETTABLE, reg, tableReg, tmpKey, 0), line)
	fs.freeReg = saved
}

// emitSetTabUp emits OP_SETTABUP or, when kIdx is no fieldKey, a fallback
// sequence (GETUPVAL + LOADK/LOADKX + SETTABLE). The value operand is a
// register when valK == 0 or a constant index when valK == 1 (the k flag).
func (fs *funcState) emitSetTabUp(upIdx, kIdx, valC, valK int, line int) {
	if fs.fieldKey(kIdx) {
		fs.emit(ABC(OP_SETTABUP, upIdx, kIdx, valC, valK), line)
		return
	}
	saved := fs.freeReg
	tmpEnv := fs.reserveReg()
	tmpKey := fs.reserveReg()
	fs.emit(ABC(OP_GETUPVAL, tmpEnv, upIdx, 0, 0), line)
	fs.loadConstant(tmpKey, kIdx, line)
	fs.emit(ABC(OP_SETTABLE, tmpEnv, tmpKey, valC, valK), line)
	fs.freeReg = saved
}

// emitSetField emits OP_SETFIELD or, when kIdx is no fieldKey, a fallback
// sequence (LOADK/LOADKX + SETTABLE). The value operand is a register when
// valK == 0 or a constant index when valK == 1 (the k flag).
func (fs *funcState) emitSetField(tableReg, kIdx, valC, valK int, line int) {
	if fs.fieldKey(kIdx) {
		fs.emit(ABC(OP_SETFIELD, tableReg, kIdx, valC, valK), line)
		return
	}
	saved := fs.freeReg
	tmpKey := fs.reserveReg()
	fs.loadConstant(tmpKey, kIdx, line)
	fs.emit(ABC(OP_SETTABLE, tableReg, tmpKey, valC, valK), line)
	fs.freeReg = saved
}

// emitSelf emits OP_SELF or, when kIdx is no fieldKey, a fallback
// sequence (MOVE + LOADK/LOADKX + GETTABLE).
func (fs *funcState) emitSelf(base, objReg, kIdx int, line int) {
	if fs.fieldKey(kIdx) {
		fs.emit(ABC(OP_SELF, base, objReg, kIdx, 0), line)
		return
	}
	saved := fs.freeReg
	// Both SELF result slots (method at base, self at base+1) must be
	// reserved before the method name gets a register — reference luaK_self
	// calls luaK_reserveregs(fs, 2) first. On entry freeReg is only base+1,
	// so allocating the key temp straight away would hand out base+1 and the
	// LOADK below would overwrite the receiver copied there by the MOVE.
	if fs.freeReg < base+2 {
		fs.freeReg = base + 2
	}
	tmpKey := fs.reserveReg()
	fs.emit(ABC(OP_MOVE, base+1, objReg, 0, 0), line)
	fs.loadConstant(tmpKey, kIdx, line)
	fs.emit(ABC(OP_GETTABLE, base, objReg, tmpKey, 0), line)
	fs.freeReg = saved
}

// addConstant adds a constant to the pool (deduplicating) and returns its index.
func (fs *funcState) addConstant(v Value) int {
	if idx, ok := fs.constLookup[v]; ok {
		return idx
	}
	idx := len(fs.proto.Constants)
	fs.proto.Constants = append(fs.proto.Constants, v)
	fs.constLookup[v] = idx
	return idx
}

// addProto adds a child prototype and returns its index (for OP_CLOSURE).
// compileFunc has already checked that the index fits.
func (fs *funcState) addProto(p *Proto) int {
	idx := len(fs.proto.Protos)
	fs.proto.Protos = append(fs.proto.Protos, p)
	return idx
}

// stringConstant returns the constant index for a string, adding it if needed.
// The string is interned via the compiler's string pool so that identical
// literals across different functions share the same Go string backing.
func (fs *funcState) stringConstant(s string) int {
	return fs.addConstant(StringValue(fs.c.internString(s)))
}

// ---------------------------------------------------------------------------
// Local variables
// ---------------------------------------------------------------------------

// limitError raises a Lua 5.5 errorlimit-style message:
//
//	too many <what> (limit is <limit>) in <where>[ near '<token>']
//
// where <where> is "main function" or "function at line N", matching the
// reference compiler's errorlimit() + luaX_syntaxerror() near-clause.
func (fs *funcState) limitError(what string, limit, line int, near string) {
	msg := fmt.Sprintf("too many %s (limit is %d)", what, limit)
	if fs.proto.LineDef == 0 {
		msg += " in main function"
	} else {
		msg += fmt.Sprintf(" in function at line %d", fs.proto.LineDef)
	}
	if near != "" {
		if near == "<eof>" {
			msg += " near <eof>"
		} else {
			msg += fmt.Sprintf(" near '%s'", near)
		}
	}
	fs.c.error(line, "%s", msg)
}

// checkVarLimitAt checks that adding count new locals won't exceed the limit,
// with explicit source line and near-token context for Lua 5.4-style messages.
// Like reference adjustlocalvars it counts only locals that occupy a register:
// inlined <const> locals are free.
func (fs *funcState) checkVarLimitAt(count int, line int, near string) {
	if fs.numRegLocals()+count > fs.c.limits.MaxVars {
		fs.limitError("local variables", fs.c.limits.MaxVars, line, near)
	}
}

// checkRegLimit checks that the current freeReg doesn't exceed the register limit.
func (fs *funcState) checkRegLimit() {
	if fs.freeReg > fs.c.limits.MaxRegs {
		fs.c.error(nil, "too many registers (limit is %d)", fs.c.limits.MaxRegs)
	}
}

// checkRegsAt verifies that a register top reached by assigning fs.freeReg
// directly (rather than through reserveReg) is within the limit, and keeps the
// high-water mark up to date. ABC() does not mask its operands, so an A or C
// field above MaxArgC silently spills into the neighbouring field instead of
// failing — reference Lua raises here, from luaK_checkstack.
func (fs *funcState) checkRegsAt(top int, line int) {
	if top > fs.maxReg {
		fs.maxReg = top
	}
	if top > fs.c.limits.MaxRegs {
		fs.limitError("registers", fs.c.limits.MaxRegs, line, "")
	}
}

// checkRegLimitAt is like checkRegLimit but emits the full Lua 5.5 errorlimit
// message (with "in function at line N near '<token>'") for the cases where the
// reference compiler reports the register limit during a declaration.
func (fs *funcState) checkRegLimitAt(line int, near string) {
	if fs.freeReg > fs.c.limits.MaxRegs {
		fs.limitError("registers", fs.c.limits.MaxRegs, line, near)
	}
}

// lookupLocal searches for an active local variable by name, returning its register.
// Inlined `<const>` locals have no register and are skipped here; callers that need
// to substitute their constant value should use lookupInlined first.
func (fs *funcState) lookupLocal(name string) (int, bool) {
	for i := len(fs.locals) - 1; i >= 0; i-- {
		lv := fs.locals[i]
		if lv.name == name && lv.startPC >= 0 {
			if lv.inlined {
				return 0, false
			}
			// Lua 5.5: a `global name` declaration shadows an enclosing local
			// of the same name declared earlier. The global was recorded with
			// the locals-list length at its declaration; if that exceeds this
			// local's index, the global is "newer" and wins, so this local is
			// not visible (resolution falls through to _ENV[name]).
			if order, ok := fs.globalEnv.declOrder[name]; ok && order > i {
				return 0, false
			}
			return lv.reg, true
		}
	}
	return 0, false
}

// lookupInlined searches for an active inlined `<const>` local by name and
// returns its compile-time constant value. Returns ok=false if no such
// inlined local is in scope (the name might still be a regular local,
// upvalue, or global — caller continues normal resolution).
func (fs *funcState) lookupInlined(name string) (Value, bool) {
	for i := len(fs.locals) - 1; i >= 0; i-- {
		lv := fs.locals[i]
		if lv.name == name && lv.startPC >= 0 {
			// A later `global name` declaration shadows this binding (Lua 5.5);
			// the name then resolves as a global, not the inlined constant.
			if order, ok := fs.globalEnv.declOrder[name]; ok && order > i {
				return Value{}, false
			}
			if lv.inlined {
				return lv.inlineVal, true
			}
			// A regular local with the same name shadows any inlined binding.
			return Value{}, false
		}
	}
	return Value{}, false
}

// declaresGlobal reports whether a `global name` declaration made by this
// function itself is in scope. Reference singlevaraux stops at the first
// function whose active variables hold such a declaration, so the name is a
// global there and in every function nested in it, whatever locals the
// enclosing functions have. Declarations inherited from an enclosing function
// (declOrder -1) are left to that function's own lookup, which orders them
// against its locals.
func (fs *funcState) declaresGlobal(name string) bool {
	order, ok := fs.globalEnv.declOrder[name]
	return ok && order >= 0
}

// needsClose returns true if any local at or above fromLocal is <close> or captured.
func (fs *funcState) needsClose(fromLocal int) bool {
	start := len(fs.locals) - (fs.nActVar - fromLocal)
	if start < 0 {
		start = 0
	}
	for i := start; i < len(fs.locals); i++ {
		if fs.locals[i].attrib == attribClose || fs.locals[i].captured {
			return true
		}
	}
	return false
}

// needsCloseTBC returns true if any local at or above fromLocal has the <close>
// attribute. Unlike needsClose, this does NOT check for captured upvalues.
// Used for tail call optimization: OP_TAILCALL already closes upvalues, so
// only <close> variables prevent tail calls.
func (fs *funcState) needsCloseTBC(fromLocal int) bool {
	start := len(fs.locals) - (fs.nActVar - fromLocal)
	if start < 0 {
		start = 0
	}
	for i := start; i < len(fs.locals); i++ {
		if fs.locals[i].attrib == attribClose {
			return true
		}
	}
	return false
}

// isConst returns true if the named local has the <const> or <close> attribute.
// Both attributes make a variable immutable (Lua 5.4 §3.3.7).
// Inlined locals are always const.
func (fs *funcState) isConst(name string) bool {
	for i := len(fs.locals) - 1; i >= 0; i-- {
		if fs.locals[i].name == name && fs.locals[i].startPC >= 0 {
			if fs.locals[i].inlined {
				return true
			}
			return fs.locals[i].attrib == attribConst || fs.locals[i].attrib == attribClose
		}
	}
	return false
}

// isConstUpvalue checks whether a captured variable is <const>. The nearest
// enclosing function that binds the name decides, as in resolveUpvalue: a
// constant of the same name further out is a different, shadowed variable.
func (c *compiler) isConstUpvalue(fs *funcState, name string) bool {
	for p := fs.parent; p != nil; p = p.parent {
		if _, ok := p.lookupLocal(name); ok {
			return p.isConst(name)
		}
	}
	return false
}

// markCaptured flags a local as captured by an inner closure's upvalue.
func (fs *funcState) markCaptured(name string) {
	for i := len(fs.locals) - 1; i >= 0; i-- {
		if fs.locals[i].name == name && fs.locals[i].startPC >= 0 {
			fs.locals[i].captured = true
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Upvalues
// ---------------------------------------------------------------------------

// lookupUpvalue checks if name is already registered as an upvalue in this function.
func (fs *funcState) lookupUpvalue(name string) (int, bool) {
	if idx, ok := fs.upvalLookup[name]; ok {
		return idx, true
	}
	return 0, false
}

// addUpvalue registers a new upvalue and returns its index.
func (fs *funcState) addUpvalue(name string, inStack bool, index int) int {
	if idx, ok := fs.upvalLookup[name]; ok {
		return idx
	}
	idx := len(fs.upvalues)
	if idx >= fs.c.limits.MaxUpvals {
		fs.c.error(nil, "too many upvalues (limit is %d) in function at line %d", fs.c.limits.MaxUpvals, fs.proto.LineDef)
		return 0
	}
	fs.upvalues = append(fs.upvalues, UpvalDesc{
		Name:    name,
		InStack: inStack,
		Index:   index,
	})
	fs.upvalLookup[name] = idx
	return idx
}

// resolveUpvalue finds a variable in enclosing functions and creates upvalue
// chain as needed.
func (c *compiler) resolveUpvalue(fs *funcState, name string) (int, bool) {
	// A `global name` declared in this function hides the enclosing
	// functions' variables, even one this function already captured.
	if fs.declaresGlobal(name) {
		return 0, false
	}
	// Already an upvalue in this function?
	if idx, ok := fs.lookupUpvalue(name); ok {
		return idx, true
	}
	// No parent? Can't resolve.
	if fs.parent == nil {
		return 0, false
	}
	// Is it a local in the parent?
	if reg, ok := fs.parent.lookupLocal(name); ok {
		fs.parent.markCaptured(name)
		return fs.addUpvalue(name, true, reg), true
	}
	// Is it an upvalue in the parent?
	if idx, ok := c.resolveUpvalue(fs.parent, name); ok {
		return fs.addUpvalue(name, false, idx), true
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Scope management
// ---------------------------------------------------------------------------

// enterScope pushes a new scope. isLoop marks it as a loop (for break resolution).
func (fs *funcState) enterScope(isLoop bool) {
	// Deep copy the current globalEnv so it can be restored on scope exit.
	saved := fs.globalEnv
	if saved.names != nil {
		cp := make(map[string]string, len(saved.names))
		for k, v := range saved.names {
			cp[k] = v
		}
		saved.names = cp
	}
	if saved.declOrder != nil {
		cp := make(map[string]int, len(saved.declOrder))
		for k, v := range saved.declOrder {
			cp[k] = v
		}
		saved.declOrder = cp
	}
	fs.scopes = append(fs.scopes, scopeInfo{
		nLocals:        fs.nActVar,
		baseReg:        fs.regTop(),
		isLoop:         isLoop,
		firstLabel:     len(fs.labels),
		firstGoto:      len(fs.pendGotos),
		savedGlobalEnv: saved,
	})
}

// leaveScope pops the current scope, emits OP_CLOSE if needed, removes
// locals, resets registers, and patches pending break jumps.
func (c *compiler) leaveScope(line int) {
	fs := c.fs
	scope := fs.scopes[len(fs.scopes)-1]
	fs.scopes = fs.scopes[:len(fs.scopes)-1]

	// blockUpval is reference Lua's bl->upval: does this block own a captured
	// or to-be-closed variable? It decides both the block's own exit OP_CLOSE
	// and, in resolveBlockCloses below, whether the jumps that left this block
	// have to close too.
	blockUpval := fs.nActVar > scope.nLocals && fs.needsClose(scope.nLocals)

	// Emit OP_CLOSE if this scope has any to-be-closed or captured variables.
	// This closes upvalues and calls __close metamethods.
	if blockUpval {
		// For a plain block scope (do/if/else), the block-exit OP_CLOSE
		// that fires __close must be attributed to the block's last
		// statement, not the construct's closing token — reference Lua emits
		// this in leaveblock with ls->lastline. blockLastLine tracks the AST
		// end line of that statement. Loop scopes are excluded: their
		// per-iteration body close is emitted explicitly elsewhere, and the
		// caller supplies the line of the loop-scope close itself (the 'end'
		// line for the generic-for closing variable).
		closeLine := line
		if !scope.isLoop && fs.blockLastLine != 0 {
			closeLine = fs.blockLastLine
		}
		fs.emit(ABC(OP_CLOSE, scope.baseReg, 0, 0, 0), closeLine)
	}

	// Remove locals from this scope.
	// Emit debug info in forward (register) order so localName works correctly,
	// then pop from the end as before.
	{
		nToRemove := fs.nActVar - scope.nLocals
		start := len(fs.locals) - nToRemove
		endPC := fs.pc()
		for i := start; i < len(fs.locals); i++ {
			if fs.locals[i].startPC >= 0 && !fs.locals[i].inlined {
				fs.addLocVar(&fs.locals[i], endPC)
			}
		}
		fs.locals = fs.locals[:start]
		fs.nActVar = scope.nLocals
	}

	// Reset freeReg past all remaining locals. We use regTop() instead
	// of scope.nLocals because the remaining locals may occupy registers
	// beyond their count (e.g., when a while loop condition temp creates
	// a gap between outer and inner locals).
	fs.freeReg = fs.regTop()

	// Restore globalEnv from before this scope.
	fs.globalEnv = scope.savedGlobalEnv

	// Remove labels from this scope
	fs.labels = fs.labels[:scope.firstLabel]

	// Settle the close for jumps whose target is already known (breaks and
	// backward gotos) before the break jumps below are patched: activating a
	// close moves the jump one slot down.
	c.resolveBlockCloses(&scope, blockUpval)

	// Adjust pending gotos that originated inside this scope: lower their
	// nLocals to the scope's initial level so that the "jumps into scope"
	// check works correctly when the label is at a higher scope.
	// A goto escaping a block with captured or to-be-closed variables is also
	// flagged as needing a close (reference Lua's gt->close in solvegotos);
	// the level it closes to is fixed later, at the label.
	for i := range fs.pendGotos {
		pg := &fs.pendGotos[i]
		if pg.nLocals > scope.nLocals {
			if blockUpval {
				pg.needClose = true
			}
			pg.nLocals = scope.nLocals
		}
		// A global declared inside the closing scope goes out of scope, so a
		// goto that escapes that scope is no longer barred by it. The scope
		// has already been popped, so it sat at depth len(scopes)+1.
		if pg.globalBarrier != "" && pg.barrierDepth > len(fs.scopes) {
			pg.globalBarrier = ""
			pg.barrierDepth = 0
		}
	}

	// Patch break jumps
	for _, e := range scope.breakJumps {
		c.patchJump(e.jumpPC)
	}
}

// findLoopScope walks the scope stack to find the innermost loop (for break).
func (fs *funcState) findLoopScope() *scopeInfo {
	for i := len(fs.scopes) - 1; i >= 0; i-- {
		if fs.scopes[i].isLoop {
			return &fs.scopes[i]
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Jump patching
// ---------------------------------------------------------------------------

// emitJump emits a JMP instruction and returns its pc.
func (fs *funcState) emitJump(line int) int {
	return fs.emit(SJ(OP_JMP, 0, 0), line)
}

// patchJump patches the jump at pc to jump to the current pc.
func (c *compiler) patchJump(jpc int) {
	c.patchJumpTo(jpc, c.fs.pc())
}

// patchJumps patches every jump in jpcs to jump to the current pc.
func (c *compiler) patchJumps(jpcs []int) {
	for _, jpc := range jpcs {
		c.patchJump(jpc)
	}
}

// patchJumpTo patches the jump at jpc to jump to target.
func (c *compiler) patchJumpTo(jpc, target int) {
	fs := c.fs
	offset := target - (jpc + 1)
	if offset > MaxSJ || offset < MinSJ {
		c.error(nil, errControlStructureTooLong)
		return
	}
	fs.proto.Code[jpc] = fs.proto.Code[jpc].SetSJ(offset)
}

// emitClosePlaceholder emits a dead OP_CLOSE, as reference Lua's newgotoentry
// does. Emitted straight after an unconditional jump it never executes; it
// reserves the slot swapInClose needs if the jump later turns out to leave the
// scope of a captured or to-be-closed variable. Its operand closes nothing, so
// even an unreachable path through it would be inert.
func (fs *funcState) emitClosePlaceholder(line int) {
	fs.emit(ABC(OP_CLOSE, fs.regTop(), 0, 0, 0), line)
}

// swapInClose activates the placeholder that follows the jump at jumpPC: the
// jump moves one slot down and an OP_CLOSE down to 'level' takes its place, so
// the close runs first. This is reference Lua's closegoto(). It returns the
// jump's new pc.
func (fs *funcState) swapInClose(jumpPC, level int) int {
	fs.proto.Code[jumpPC+1] = fs.proto.Code[jumpPC]
	fs.proto.Code[jumpPC] = ABC(OP_CLOSE, level, 0, 0, 0)
	return jumpPC + 1
}

// threadJumps points every jump that lands on another jump straight at the
// final target, as reference Lua's luaK_finish does. Besides saving the hops,
// it keeps a line hook from reporting the lines of the jumps in between.
func threadJumps(code []Instruction) {
	for pc, inst := range code {
		if inst.OpCode() != OP_JMP {
			continue
		}
		target := pc
		for hops := 0; hops < 100; hops++ { // a loop of jumps has no end
			if target >= len(code) || code[target].OpCode() != OP_JMP {
				break
			}
			target += code[target].SJ() + 1
		}
		if offset := target - (pc + 1); offset >= MinSJ && offset <= MaxSJ {
			code[pc] = inst.SetSJ(offset)
		}
	}
}

// finishReturns gives the instructions that leave p the operands the reference
// VM needs, as reference Lua's luaK_finish does. GoLua's own VM works out both
// facts at run time and ignores these operands, but string.dump writes the code
// out for either VM to run.
//
// k says that the function has variables that may need closing, which OP_RETURN0
// and OP_RETURN1 never do. C, when not zero, says that the function keeps its
// extra arguments hidden below the frame and has C-1 fixed parameters: the
// reference VM needs the count to find the frame's real start.
func finishReturns(p *Proto) {
	needClose := false
	for _, sub := range p.Protos {
		for _, uv := range sub.Upvalues {
			needClose = needClose || uv.InStack
		}
	}
	for _, inst := range p.Code {
		if op := inst.OpCode(); op == OP_TBC || op == OP_TFORPREP {
			needClose = true
			break
		}
	}
	hidden := p.IsVarArg && !p.HasNamedVarArg
	if !needClose && !hidden {
		return
	}
	k, c := 0, 0
	if needClose {
		k = 1
	}
	if hidden {
		c = p.NumParams + 1
	}
	for pc, inst := range p.Code {
		switch inst.OpCode() {
		case OP_RETURN0:
			p.Code[pc] = ABC(OP_RETURN, inst.A(), 1, c, k)
		case OP_RETURN1:
			p.Code[pc] = ABC(OP_RETURN, inst.A(), 2, c, k)
		case OP_RETURN, OP_TAILCALL:
			p.Code[pc] = ABC(inst.OpCode(), inst.A(), inst.B(), c, k)
		}
	}
}

// activateClose installs the OP_CLOSE for a jump whose target is already known,
// re-patching the jump because it moved one slot down.
func (c *compiler) activateClose(e *pendingClose) {
	if e.active {
		return
	}
	e.active = true
	e.jumpPC = c.fs.swapInClose(e.jumpPC, e.level)
	if e.targetPC >= 0 {
		c.patchJumpTo(e.jumpPC, e.targetPC)
	}
}

// recordJumpClose registers a jump whose destination level is already known (a
// break or a backward goto) so that the blocks it leaves can still give it an
// OP_CLOSE. dstLocals/level describe the destination; targetPC is the resolved
// jump target, or -1 when the jump is patched later. closed says the close was
// already emitted in front of the jump. A dead placeholder is emitted only when
// the question is still open. The returned entry stays valid after pruning, so
// callers may hold on to it (compileBreakStmt does, to patch the jump later).
func (c *compiler) recordJumpClose(jumpPC, targetPC, dstLocals, level, line int, closed bool) *pendingClose {
	fs := c.fs
	e := &pendingClose{
		jumpPC:    jumpPC,
		targetPC:  targetPC,
		nLocals:   fs.nActVar,
		dstLocals: dstLocals,
		level:     level,
		active:    closed,
	}
	// A jump that leaves no variable's scope can never need a close, and one
	// that already has it needs nothing more; neither goes on the pending list.
	if !closed && fs.nActVar > dstLocals {
		fs.emitClosePlaceholder(line)
		fs.pendCloses = append(fs.pendCloses, e)
	}
	return e
}

// resolveBlockCloses settles, at block exit, which of the jumps that left this
// block need an OP_CLOSE. This is reference Lua's solvegotos()/closegoto():
// the decision uses the block's final "has captured variables" flag, not what
// happened to be captured when the jump was compiled. Settled jumps are dropped
// from the pending list, as reference does, so deeply nested code does not
// rescan them at every block exit.
func (c *compiler) resolveBlockCloses(scope *scopeInfo, blockUpval bool) {
	fs := c.fs
	kept := fs.pendCloses[:0]
	for _, e := range fs.pendCloses {
		if e.nLocals <= scope.nLocals { // jump did not originate inside this block
			kept = append(kept, e)
			continue
		}
		// The destination lies in this block when its level is at or above the
		// block's own; otherwise the jump escapes outwards and outer blocks
		// still get a say.
		reached := e.dstLocals >= scope.nLocals
		if blockUpval && (!reached || e.dstLocals < e.nLocals) {
			c.activateClose(e)
		}
		if reached {
			continue // settled: drop from the pending list
		}
		e.nLocals = scope.nLocals
		kept = append(kept, e)
	}
	fs.pendCloses = kept
}

// markGlobalBarrier records a Lua 5.5 global declaration as a scope barrier
// for any goto pending at the current block level. Reference Lua treats a
// `global x` / `global *` declaration like a variable declaration: a goto that
// appears before it cannot jump past it into a (non-block-end) label, raising
// "<goto g> at line N jumps into the scope of 'x'" (or '*' for a wildcard).
// barrierName is the declared name, or "*" for a wildcard declaration.
func (c *compiler) markGlobalBarrier(barrierName string) {
	fs := c.fs
	depth := len(fs.scopes)
	for i := range fs.pendGotos {
		pg := &fs.pendGotos[i]
		// Only gotos at this block level (same nActVar) are affected; a goto
		// from a deeper, already-closed scope has been moved out and a goto
		// from an enclosing scope cannot target a label inside this one.
		if pg.globalBarrier == "" && pg.nLocals >= fs.nActVar {
			pg.globalBarrier = barrierName
			pg.barrierDepth = depth
		}
	}
}

// ---------------------------------------------------------------------------
// Shared helpers
// ---------------------------------------------------------------------------

// checkGlobalRead verifies that a global name is allowed to be read under
// the current Lua 5.5 global declaration rules. Like reference buildvar it
// checks the declaration of the name first and _ENV after it.
func (c *compiler) checkGlobalRead(name string, node ast.Node) {
	c.checkGlobalAccess(name, node)
}

// checkGlobalWrite verifies that a global name is allowed to be written under
// the current Lua 5.5 global declaration rules.
func (c *compiler) checkGlobalWrite(name string, node ast.Node) {
	if attrib, ok := c.checkGlobalAccess(name, node); ok && attrib == attribConst {
		c.error(node, errAssignToConst, name)
	}
}

// checkGlobalAccess raises the errors common to reading and writing a global
// and returns the attribute it was declared with.
func (c *compiler) checkGlobalAccess(name string, node ast.Node) (attrib string, ok bool) {
	ge := &c.fs.globalEnv
	if ge.explicit {
		var declared bool
		if attrib, declared = ge.names[name]; !declared {
			if !ge.star {
				c.error(node, errVarNotDeclared, name)
				return "", false
			}
			attrib = ge.starAttr
		}
	}
	return attrib, c.checkEnvForGlobal(name, node)
}

// envDeclaredGlobal reports whether every global access must fail because _ENV
// has been declared via a `global _ENV` statement. In Lua 5.5 a global access
// compiles to _ENV[name]; if _ENV itself resolves as a global rather than an
// upvalue/local, the compiler raises "_ENV is global when accessing variable
// 'name'" (lparser.c buildglobal). That includes the name _ENV itself, which is
// then a global like any other. A local _ENV declared after the `global _ENV`,
// here or in an enclosing function, suppresses it.
func (c *compiler) envDeclaredGlobal() bool {
	fs := c.fs
	if _, ok := fs.globalEnv.names[envUpvalueName]; !ok {
		return false
	}
	if _, ok := fs.lookupLocal(envUpvalueName); ok {
		return false
	}
	_, ok := c.resolveUpvalue(fs, envUpvalueName)
	return !ok
}

// checkEnvForGlobal raises the error for accessing global 'name' while _ENV is
// itself declared global. It reports whether the access is allowed.
func (c *compiler) checkEnvForGlobal(name string, node ast.Node) bool {
	if c.envDeclaredGlobal() {
		c.error(node, errEnvIsGlobal, name)
		return false
	}
	return true
}

// resolveEnv returns the upvalue index for _ENV (the global environment table).
func (c *compiler) resolveEnv() int {
	fs := c.fs
	if idx, ok := fs.lookupUpvalue(envUpvalueName); ok {
		return idx
	}
	idx, _ := c.resolveUpvalue(fs, envUpvalueName)
	return idx
}

// isMultiRet returns true for expressions that can produce multiple results:
// function calls, method calls, and vararg (...).
func isMultiRet(e ast.Expr) bool {
	switch e.(type) {
	case *ast.FuncCallExpr, *ast.MethodCallExpr, *ast.VarArgExpr:
		return true
	}
	return false
}

// ceilLog2 returns ceil(log2(x)) for x > 0. NEWTABLE holds the size of the hash
// part as ceilLog2(n)+1, or 0 for none, and allocates 2^ceilLog2(n) slots.
func ceilLog2(x int) int {
	return bits.Len(uint(x - 1))
}
