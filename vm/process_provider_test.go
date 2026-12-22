package vm

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func spawnLimited(t *testing.T, ctx context.Context, cmdline string) LuaProcess {
	t.Helper()
	p, err := NewDefaultProcessProvider().Spawn(ctx, "sh", []string{"-c", cmdline},
		ProcessOptions{Stdout: true, Stderr: true, OutputLimit: 8 << 10})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Kill() })
	return p
}

func expectDone(t *testing.T, p LuaProcess) {
	t.Helper()
	select {
	case <-p.(LuaProcessLifecycle).Done():
	case <-time.After(20 * time.Second):
		t.Fatal("process did not complete")
	}
}

func TestOutputLimitBlocksWriter(t *testing.T) {
	p := spawnLimited(t, context.Background(), "head -c 1000000 /dev/zero")
	time.Sleep(200 * time.Millisecond)
	if p.IsComplete() {
		t.Error("process finished with its output unread")
	}
	data, err := io.ReadAll(readerFunc(p.Read))
	if err != nil || len(data) != 1000000 {
		t.Errorf("read %d bytes, err %v", len(data), err)
	}
	expectDone(t, p)
}

func TestOutputLimitLiftedByWait(t *testing.T) {
	p := spawnLimited(t, context.Background(), "head -c 1000000 /dev/zero; head -c 1000000 /dev/zero >&2")
	if _, ok := p.WaitTimeout(20 * time.Second); !ok {
		t.Fatal("process did not complete")
	}
	out, _ := io.ReadAll(readerFunc(p.Read))
	errs, _ := io.ReadAll(readerFunc(p.ReadStderr))
	if len(out) != 1000000 || len(errs) != 1000000 {
		t.Errorf("read %d and %d bytes", len(out), len(errs))
	}
}

func TestOutputLimitAllowsLongLine(t *testing.T) {
	p := spawnLimited(t, context.Background(), "head -c 100000 /dev/zero | tr '\\0' x; echo; echo end")
	for _, want := range []string{strings.Repeat("x", 100000), "end"} {
		if line, err := p.ReadLine(); err != nil || line != want {
			t.Fatalf("got a line of %d bytes, err %v", len(line), err)
		}
	}
	expectDone(t, p)
}

func TestCancelEndsBlockedWriter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := spawnLimited(t, ctx, "yes")
	time.Sleep(50 * time.Millisecond)
	cancel()
	expectDone(t, p)
}

func TestCloseOutputEndsBlockedRead(t *testing.T) {
	p := spawnLimited(t, context.Background(), "sleep 0.3")
	done := make(chan error, 1)
	go func() {
		_, err := p.Read(make([]byte, 1))
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	p.(LuaProcessLifecycle).CloseOutput()
	select {
	case err := <-done:
		if err != io.EOF {
			t.Errorf("got %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("read still blocked")
	}
	expectDone(t, p)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }
