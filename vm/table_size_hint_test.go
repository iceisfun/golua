package vm

import (
	"fmt"
	"testing"
)

// A size hint must not be observable: a hinted table behaves like one that
// grew key by key, whatever the number and kind of keys that arrive.
func TestHashSizeHintIsTransparent(t *testing.T) {
	fill := func(tbl *Table, n int) {
		for i := 0; i < n; i++ {
			tbl.SetString(fmt.Sprintf("k%d", i), NewInt(int64(i)))
			if i%5 == 4 {
				tbl.SetInt(1000+i, NewInt(int64(i)))
			}
			if i%7 == 6 {
				tbl.SetString(fmt.Sprintf("k%d", i-3), Nil)
			}
		}
	}
	dump := func(tbl *Table) (s string) {
		for k, v := tbl.MustNext(Nil); !k.IsNil(); k, v = tbl.MustNext(k) {
			s += k.String() + "=" + v.String() + " "
		}
		return s
	}
	for _, n := range []int{0, 1, 2, 3, 8, 9, 12, 13, 14, 15, 40} {
		plain := NewEmptyTable()
		fill(plain, n)
		want := dump(plain)
		for _, hint := range []int{-1, 0, 1, 2, 3, 8, 9, 12, 13, 48, 1025} {
			atBirth := NewTableWithSize(0, hint)
			fill(atBirth, n)

			empty := NewEmptyTable()
			empty.EnsureHashSize(hint)
			fill(empty, n)

			filled := NewEmptyTable()
			fill(filled, n)
			filled.EnsureHashSize(hint)

			for name, tbl := range map[string]*Table{"NewTableWithSize": atBirth, "EnsureHashSize": empty, "EnsureHashSize after": filled} {
				if err := tbl.checkInvariants(); err != nil {
					t.Errorf("%s(%d), %d keys: %v", name, hint, n, err)
				}
				if got := dump(tbl); got != want {
					t.Errorf("%s(%d), %d keys: got %q, want %q", name, hint, n, got, want)
				}
			}
		}
	}
}
