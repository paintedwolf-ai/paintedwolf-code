//go:build unix

package descriptors

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"sync"
	"syscall"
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
	_, err = w.WriteString("hi")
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

func TestReadFileContextEdgeCases(t *testing.T) {
	if _, err := pollFD(uintptr(math.MaxInt32) + 1); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("pollFD overflow = %v, want EBADF", err)
	}

	r, w, err := os.Pipe()
	testutil.FailErr(t, "create pipe", err)
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

	if n, err := ReadFileContext(t.Context(), context.Background(), r, nil); n != 0 || err != nil {
		t.Fatalf("zero-length read = (%d, %v), want (0, nil)", n, err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	var buf [4]byte
	if _, err := ReadFileContext(canceled, context.Background(), r, buf[:]); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled ctx = %v, want context.Canceled", err)
	}
	if _, err := ReadFileContext(t.Context(), canceled, r, buf[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("pre-canceled scopeCtx = %v, want io.EOF", err)
	}

	// Blocked read wakes when scopeCtx is canceled.
	scopeBase, cancelScope := context.WithCancel(t.Context())
	defer cancelScope()
	scopeCtx := &cancelNoticeContext{Context: scopeBase, registered: make(chan struct{})}
	scopeErrCh := make(chan error, 1)
	go func() {
		var b [1]byte
		_, rerr := ReadFileContext(context.Background(), scopeCtx, r, b[:])
		scopeErrCh <- rerr
	}()
	<-scopeCtx.registered
	cancelScope()
	if rerr := <-scopeErrCh; !errors.Is(rerr, io.EOF) {
		t.Fatalf("blocked read canceled by scopeCtx = %v, want io.EOF", rerr)
	}

	// Blocked read wakes when bytes arrive on the pipe.
	dataBase, cancelData := context.WithCancel(t.Context())
	defer cancelData()
	dataCtx := &cancelNoticeContext{Context: dataBase, registered: make(chan struct{})}
	dataRes := make(chan string, 1)
	go func() {
		var b [4]byte
		n, rerr := ReadFileContext(dataCtx, context.Background(), r, b[:])
		if rerr != nil {
			dataRes <- "ERR:" + rerr.Error()
			return
		}
		dataRes <- string(b[:n])
	}()
	<-dataCtx.registered
	_, err = w.WriteString("ok")
	testutil.FailErr(t, "write wake bytes", err)
	if got := <-dataRes; got != "ok" {
		t.Fatalf("blocked read data = %q, want %q", got, "ok")
	}

	// Closed descriptor returns false for FileReady and an error for ReadFileContext.
	testutil.FailErr(t, "close reader", r.Close())
	if FileReady(r) {
		t.Fatal("closed file reported FileReady = true")
	}
	if _, err := ReadFileContext(t.Context(), context.Background(), r, buf[:]); err == nil {
		t.Fatal("closed file ReadFileContext = nil, want error")
	}
}
