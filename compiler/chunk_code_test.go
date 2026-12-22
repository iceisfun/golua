package compiler

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func disassemble(code []Instruction) string {
	var b strings.Builder
	for _, inst := range code {
		b.WriteString(fmt.Sprintf("%d A=%d B=%d C=%d k=%d", inst.OpCode(), inst.A(), inst.B(), inst.C(), inst.K()))
		b.WriteByte('\n')
	}
	return b.String()
}

// TestToLua54Layout checks the instructions that ToLua54 has to insert, and
// that jumps, lines and the ranges of locals follow the ones they belong to.
func TestToLua54Layout(t *testing.T) {
	long := StringValue(strings.Repeat("k", 41))
	ret := ABC(OP_RETURN0, 0, 1, 0, 0)
	for _, tt := range []struct {
		name     string
		proto    Proto
		want     []Instruction
		lines    []int
		maxStack int
	}{
		{
			name: "long key under a jump",
			proto: Proto{
				MaxStack:  3,
				Constants: []Value{long},
				Code: []Instruction{
					ABC(OP_TEST, 0, 0, 0, 0), SJ(OP_JMP, 1, 0),
					ABC(OP_GETFIELD, 1, 0, 0, 0),
					SJ(OP_JMP, -4, 0), ret},
				Lines: []int{1, 1, 2, 3, 4},
			},
			want: []Instruction{
				ABC(OP_TEST, 0, 0, 0, 0), SJ(OP_JMP, 2, 0),
				ABx(OP_LOADK, 3, 0), ABC(OP_GETTABLE, 1, 0, 3, 0),
				SJ(OP_JMP, -5, 0), ret},
			lines:    []int{1, 1, 2, 2, 3, 4},
			maxStack: 4,
		},
		{
			name: "condition without a jump",
			proto: Proto{MaxStack: 2,
				Code:  []Instruction{ABC(OP_TEST, 0, 0, 0, 1), ABC(OP_MOVE, 0, 1, 0, 0), ret},
				Lines: []int{1, 2, 3}},
			// A true test skips the first jump, and with it goes to the
			// instruction after the next, as the skipped one did.
			want: []Instruction{ABC(OP_TEST, 0, 0, 0, 1), SJ(OP_JMP, 1, 0), SJ(OP_JMP, 1, 0),
				ABC(OP_MOVE, 0, 1, 0, 0), ret},
			lines:    []int{1, 1, 1, 2, 3},
			maxStack: 2,
		},
		{
			name: "skip over an instruction that grows",
			proto: Proto{MaxStack: 2, Constants: []Value{long},
				Code:  []Instruction{ABC(OP_LFALSESKIP, 0, 0, 0, 0), ABC(OP_GETFIELD, 1, 0, 0, 0), ret},
				Lines: []int{1, 2, 3}},
			want: []Instruction{ABC(OP_LOADFALSE, 0, 0, 0, 0), SJ(OP_JMP, 2, 0),
				ABx(OP_LOADK, 2, 0), ABC(OP_GETTABLE, 1, 0, 2, 0), ret},
			lines:    []int{1, 1, 2, 2, 3},
			maxStack: 3,
		},
		{
			name: "constant with a large index",
			proto: Proto{MaxStack: 2,
				Code: []Instruction{ABx(OP_LOADKX, 0, 0), Ax(OP_EXTRAARG, 1<<18), ret}},
			want:     []Instruction{ABx(OP_LOADKX, 0, 0), Ax(lua54ExtraArg, 1<<18), ret},
			maxStack: 2,
		},
		{
			// Lua 5.4 may clear the registers after that of a new object.
			name: "new object below a register in use",
			proto: Proto{MaxStack: 4,
				Protos: []*Proto{{Upvalues: []UpvalDesc{{InStack: true, Index: 2}}}},
				Code: []Instruction{
					ABx(OP_CLOSURE, 3, 0), // captures register 2
					vABC(OP_NEWTABLE, 0, 0, 0, 0), ABC(OP_CLOSE, 1, 0, 0, 0),
					vABC(OP_NEWTABLE, 2, 0, 0, 0), // register 3 is read below
					ABC(OP_CONCAT, 0, 2, 0, 0), ABC(OP_RETURN, 0, 5, 0, 0)}},
			want: []Instruction{
				ABx(OP_CLOSURE, 3, 0),
				ABC(OP_NEWTABLE, 4, 0, 0, 0), Ax(lua54ExtraArg, 0), ABC(OP_MOVE, 0, 4, 0, 0),
				ABC(OP_CLOSE, 1, 0, 0, 0),
				ABC(OP_NEWTABLE, 4, 0, 0, 0), Ax(lua54ExtraArg, 0), ABC(OP_MOVE, 2, 4, 0, 0),
				ABC(OP_MOVE, 4, 0, 0, 0), ABC(OP_MOVE, 5, 1, 0, 0), ABC(OP_CONCAT, 4, 2, 0, 0),
				ABC(OP_MOVE, 0, 4, 0, 0),
				ABC(OP_RETURN, 0, 5, 0, 1)},
			maxStack: 6,
		},
		{
			name: "code that runs off its end",
			proto: Proto{MaxStack: 1, LastLine: 9,
				Code: []Instruction{ABC(OP_LOADNIL, 0, 0, 0, 0)}, Lines: []int{4}},
			want:     []Instruction{ABC(OP_LOADNIL, 0, 0, 0, 0), ret},
			lines:    []int{4, 9},
			maxStack: 2,
		},
		{
			name: "tail call in a vararg function",
			proto: Proto{MaxStack: 2, IsVarArg: true, NumParams: 1,
				Code: []Instruction{ABC(OP_VARARGPREP, 1, 0, 0, 0), ABC(OP_TAILCALL, 0, 1, 0, 0)}},
			want: []Instruction{ABC(lua54VarArgPrep, 1, 0, 0, 0), ABC(OP_TAILCALL, 0, 1, 2, 0),
				ABC(OP_RETURN, 0, 0, 2, 0)},
			maxStack: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := slices.Clone(tt.proto.Code)
			got, err := ToLua54(&tt.proto)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Code, tt.want) {
				t.Errorf("got\n%swant\n%s", disassemble(got.Code), disassemble(tt.want))
			}
			if tt.lines != nil && !slices.Equal(got.Lines, tt.lines) {
				t.Errorf("got lines %v, want %v", got.Lines, tt.lines)
			}
			if got.MaxStack != tt.maxStack {
				t.Errorf("got %d registers, want %d", got.MaxStack, tt.maxStack)
			}
			if !slices.Equal(tt.proto.Code, before) {
				t.Error("ToLua54 changed its argument")
			}
			if _, err := fromLua54(got); err != nil {
				t.Errorf("cannot be read back: %v", err)
			}
		})
	}
}

// TestToLua54Limits: a function that Lua 5.4 cannot run is not translated.
func TestToLua54Limits(t *testing.T) {
	p := &Proto{MaxStack: 255, Constants: []Value{StringValue(strings.Repeat("k", 41))},
		Code: []Instruction{ABC(OP_GETFIELD, 1, 0, 0, 0), ABC(OP_RETURN0, 0, 1, 0, 0)}}
	if _, err := ToLua54(p); err == nil || !strings.Contains(err.Error(), "registers") {
		t.Errorf("got error %v, want one about registers", err)
	}
}
