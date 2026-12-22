package stdlib

import (
	"github.com/iceisfun/golua/v2/vm"
)

// library lists fields of a library table in the order they are registered,
// which is the order pairs() visits them in. The function values are created
// once and shared by every VM: they carry no upvalues, and Lua code cannot
// change them.
type library []libraryField

type libraryField struct {
	name  string
	value vm.Value
}

// newLibraryTable returns a table holding the fields of lib, with room for
// extra more.
func newLibraryTable(lib library, extra int) *vm.Table {
	t := vm.NewTableWithSize(0, len(lib)+extra)
	lib.addTo(t)
	return t
}

// addTo sets the fields of lib in t.
func (lib library) addTo(t *vm.Table) {
	for i := range lib {
		t.SetString(lib[i].name, lib[i].value)
	}
}
