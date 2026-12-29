package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stubAppStart struct {
	stopped bool
	calls   int
}

func (s *stubAppStart) Exited() <-chan error { return nil }
func (s *stubAppStart) Stop() bool {
	s.calls++
	return s.stopped
}

func TestDialOrStartAtTimeoutMessageReflectsWhetherInstanceWasStopped(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "absent.sock")

	unowned := &stubAppStart{stopped: false}
	_, err := dialOrStartAt(context.Background(), socketPath, func(context.Context) (appStart, error) {
		return unowned, nil
	}, 20*time.Millisecond, 5*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error for unowned launch")
	}
	if strings.Contains(err.Error(), "stopped the instance this command started") {
		t.Fatalf("unowned timeout claimed an instance was stopped: %v", err)
	}
	if unowned.calls != 1 {
		t.Fatalf("unowned Stop calls = %d, want 1", unowned.calls)
	}

	owned := &stubAppStart{stopped: true}
	_, err = dialOrStartAt(context.Background(), socketPath, func(context.Context) (appStart, error) {
		return owned, nil
	}, 20*time.Millisecond, 5*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error for owned launch")
	}
	if !strings.Contains(err.Error(), "stopped the instance this command started") {
		t.Fatalf("owned timeout did not report stopping its instance: %v", err)
	}
	if owned.calls != 1 {
		t.Fatalf("owned Stop calls = %d, want 1", owned.calls)
	}
}
