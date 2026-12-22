package bench

import "testing"

func BenchmarkStringFormat(b *testing.B) {
	benchmarkScript(b, "string_format.lua")
}

func BenchmarkStringBuild(b *testing.B) {
	benchmarkScript(b, "string_build.lua")
}

func BenchmarkStringPattern(b *testing.B) {
	benchmarkScript(b, "string_pattern.lua")
}

func BenchmarkTableLib(b *testing.B) {
	benchmarkScript(b, "table_lib.lua")
}

func BenchmarkMathLib(b *testing.B) {
	benchmarkScript(b, "math_lib.lua")
}
