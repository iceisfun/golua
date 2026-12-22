package vm

import (
	"context"
	"testing"
)

func TestHostStdinNilContext(t *testing.T) {
	var none context.Context
	if !HostStdinRequested(WithHostStdin(none)) {
		t.Error("WithHostStdin(nil) does not request the host's stdin")
	}
	if HostStdinRequested(WithoutHostStdin(none)) {
		t.Error("WithoutHostStdin(nil) requests the host's stdin")
	}
	if HostStdinRequested(none) {
		t.Error("a nil context requests the host's stdin")
	}
	if ok, how, code := NewDefaultExecProvider().Execute(none, "exit 3"); ok || how != "exit" || code != 3 {
		t.Errorf("Execute(nil, ...) = %v, %q, %d; want false, \"exit\", 3", ok, how, code)
	}
}
