//go:build unix

package descriptors

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type cancelNoticeContext struct {
	context.Context
	mu         sync.Mutex
	calls      int
	registered chan struct{}
}

func (c *cancelNoticeContext) Done() <-chan struct{} {
	c.mu.Lock()
	c.calls++
	if c.calls == 2 {
		close(c.registered)
	}
	c.mu.Unlock()
	return c.Context.Done()
}

func TestReadFileContextAndFileReadyAfterExternalInheritance(t *testing.T) {
	r, w, err := os.Pipe()
	testutil.FailErr(t, "create pipe", err)
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

	// Real external launch switches the pipe to blocking mode via f.Fd().
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "exit 0")
	cmd.Stdin = r
	testutil.FailErr(t, "run external command", cmd.Run())

	if FileReady(r) {
		t.Fatal("empty open pipe reported FileReady = true")
	}

	// Canceled read interrupts without consuming subsequent bytes.
	baseCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	readCtx := &cancelNoticeContext{Context: baseCtx, registered: make(chan struct{})}
	errCh := make(chan error, 1)
	go func() {
		var b [1]byte
		_, rerr := ReadFileContext(readCtx, context.Background(), r, b[:])
		errCh <- rerr
	}()
	<-readCtx.registered
	cancel()
	if rerr := <-errCh; !errors.Is(rerr, context.Canceled) {
		t.Fatalf("blocked ReadFileContext = %v, want context.Canceled", rerr)
	}

	// Buffered bytes: FileReady is true without consuming bytes, and ReadFileContext reads them.
	_, err = w.Write([]byte("hi"))
	testutil.FailErr(t, "write pipe", err)
	if !FileReady(r) {
		t.Fatal("pipe with buffered bytes reported FileReady = false")
	}
	var got [2]byte
	n, err := ReadFileContext(t.Context(), context.Background(), r, got[:])
	testutil.FailErr(t, "read buffered bytes", err)
	if n != 2 || string(got[:]) != "hi" {
		t.Fatalf("read = (%d, %q), want (2, %q)", n, string(got[:n]), "hi")
	}

	// Closed writer (EOF): FileReady is true and ReadFileContext returns io.EOF.
	testutil.FailErr(t, "close writer", w.Close())
	if !FileReady(r) {
		t.Fatal("closed pipe reported FileReady = false")
	}
	var eofBuf [1]byte
	if n, err := ReadFileContext(t.Context(), context.Background(), r, eofBuf[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("read at EOF = (%d, %v), want (0, io.EOF)", n, err)
	}
}
