package bench

import "testing"

func BenchmarkCoroutinePingPong(b *testing.B) {
	benchmarkScript(b, "coroutine_pingpong.lua")
}

func BenchmarkBinaryTrees(b *testing.B) {
	benchmarkScript(b, "binarytrees.lua")
}

func BenchmarkFib(b *testing.B) {
	benchmarkScript(b, "fib.lua")
}

func BenchmarkOOP(b *testing.B) {
	benchmarkScript(b, "oop.lua")
}

func BenchmarkClosures(b *testing.B) {
	benchmarkScript(b, "closures.lua")
}

func BenchmarkNativeCalls(b *testing.B) {
	benchmarkScript(b, "native_calls.lua")
}
