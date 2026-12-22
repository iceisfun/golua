package vm

import (
	"fmt"
	"testing"
)

var benchTableSink *Table

// benchmarkRecord builds an n-field record the way a table constructor
// ({name = ..., id = ...}) does when hinted, and the way field-by-field
// assignment to an empty table does when not.
func benchmarkRecord(b *testing.B, n int, hinted bool) {
	keys := make([]Value, n)
	for i := range keys {
		keys[i] = NewString(fmt.Sprintf("field_%d", i))
	}
	hint := 0
	if hinted {
		hint = n
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		t := NewTableWithSize(0, hint)
		for _, k := range keys {
			t.setStringValue(k, k)
		}
		benchTableSink = t
	}
}

func BenchmarkTableRecord(b *testing.B) {
	for _, n := range []int{4, 8, 9, 12, 16, 24, 40} {
		b.Run(fmt.Sprintf("ctor%d", n), func(b *testing.B) { benchmarkRecord(b, n, true) })
		b.Run(fmt.Sprintf("assign%d", n), func(b *testing.B) { benchmarkRecord(b, n, false) })
	}
}

// BenchmarkTableAppend fills an array one element at a time.
func BenchmarkTableAppend(b *testing.B) {
	for _, n := range []int{100, 1000, 10000, 100000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				t := NewEmptyTable()
				for j := 1; j <= n; j++ {
					t.SetInt(j, NewInt(int64(j)))
				}
				benchTableSink = t
			}
		})
	}
}

// BenchmarkTableUpdate overwrites existing keys of each hash storage class.
func BenchmarkTableUpdate(b *testing.B) {
	const n = 1000
	for _, c := range []struct {
		name string
		key  func(i int) Value
	}{
		{"int", func(i int) Value { return NewInt(int64(i+1) * 97) }},
		{"table", func(i int) Value { return NewTable(NewEmptyTable()) }},
	} {
		b.Run(c.name, func(b *testing.B) {
			t := NewEmptyTable()
			keys := make([]Value, n)
			for i := range keys {
				keys[i] = c.key(i)
				t.MustSet(keys[i], True)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				t.MustSet(keys[i%n], True)
			}
		})
	}
}

// BenchmarkTableSlidingWindow pushes at the tail and deletes at the head of a
// queue that never drains.
func BenchmarkTableSlidingWindow(b *testing.B) {
	b.ReportAllocs()
	t := NewEmptyTable()
	const window = 100
	for i := 1; i <= b.N; i++ {
		// Restart before the array part's size cap would stop the run.
		j := i % 4000000
		if j == 0 {
			t = NewEmptyTable()
			continue
		}
		t.SetInt(j, True)
		if j > window {
			t.SetInt(j-window, Nil)
		}
	}
}

// BenchmarkTableHashFill fills the hash part with sparse integer keys.
func BenchmarkTableHashFill(b *testing.B) {
	for _, n := range []int{1000, 100000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				t := NewEmptyTable()
				for j := 1; j <= n; j++ {
					t.SetInt(j*97, True)
				}
				benchTableSink = t
			}
		})
	}
}
