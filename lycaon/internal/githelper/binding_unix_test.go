//go:build linux || darwin

package githelper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBindingValidationFailedBindAndCleanup(t *testing.T) {
	if _, err := NewBinding(""); err == nil {
		t.Fatal("empty git binary was accepted")
	}
	if _, err := NewBinding("/missing/git-binary"); err == nil {
		t.Fatal("missing git binary was accepted")
	}
	if _, err := Dial(""); err == nil {
		t.Fatal("empty socket path was accepted")
	}
	if _, err := Dial("relative/socket"); !errors.Is(err, ErrRelativeSocket) {
		t.Fatalf("relative socket path = %v", err)
	}

	self, err := os.Executable()
	testutil.FailErr(t, "resolve test binary", err)
	binding, err := NewBinding(self)
	testutil.FailErr(t, "new binding", err)

	exited := exec.Command("true")
	testutil.FailErr(t, "run exited process", exited.Run())
	if err := binding.Bind(exited.Process.Pid); err == nil {
		t.Fatal("bound an exited process")
	}
	if binding.BindError() == nil {
		t.Fatal("failed bind recorded no BindError")
	}
	if err := binding.Bind(os.Getpid()); err == nil {
		t.Fatal("rebound after failed bind")
	}

	before := descriptors.Process().Snapshot().ByClass
	ln, dir, err := Listen(t.Context(), "probe")
	testutil.FailErr(t, "listen", err)
	socketPath := filepath.Join(dir, "probe")
	clientDone := make(chan error, 1)
	unverifiedBinding, err := NewBinding(self)
	testutil.FailErr(t, "new binding", err)
	go func() {
		conn, acceptErr := ln.AcceptUnix()
		if acceptErr != nil {
			clientDone <- acceptErr
			return
		}
		defer func() { _ = conn.Close() }()
		if got := descriptors.Process().Snapshot().ByClass[descriptors.Socket]; got != before[descriptors.Socket]+1 {
			clientDone <- fmt.Errorf("accepted peer missing admission")
			return
		}
		_, verifyErr := unverifiedBinding.Verify(context.Background(), conn.UnixConn, time.Now().Add(5*time.Second))
		clientDone <- verifyErr
	}()
	dialed, err := Dial(socketPath)
	testutil.FailErr(t, "dial", err)
	defer func() { _ = dialed.Close() }()
	unverifiedBinding.Close()
	if verifyErr := <-clientDone; !errors.Is(verifyErr, ErrClosed) {
		t.Fatalf("Verify after Close = %v, want %v", verifyErr, ErrClosed)
	}
	if unverifiedBinding.BindError() != nil {
		t.Fatalf("Close before Bind recorded BindError = %v", unverifiedBinding.BindError())
	}
	_ = ln.Close()
	_ = os.RemoveAll(dir)
}
