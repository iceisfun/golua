package parser

import (
	"testing"

	"github.com/iceisfun/golua/v2/ast"
)

// A for statement cut off before '=' or 'in' is left out of the partial AST
// rather than standing in it as a do block with no body.
func TestParsePartialIncompleteFor(t *testing.T) {
	for _, src := range []string{
		"local a = 1\nfor", "local a = 1\nfor i", "local a = 1\nfor k v in pairs(t) do end",
	} {
		block, err := ParsePartial("x", src)
		if err == nil {
			t.Errorf("%q: expected a syntax error", src)
		}
		if len(block.Stmts) != 1 {
			t.Errorf("%q: got %d statements, want only the local", src, len(block.Stmts))
			continue
		}
		if _, ok := block.Stmts[0].(*ast.LocalStmt); !ok {
			t.Errorf("%q: got %T, want *ast.LocalStmt", src, block.Stmts[0])
		}
	}
}
