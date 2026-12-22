package testutil

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

func pendingWaitReport() string {
	var report strings.Builder
	writePendingWaits(&report)
	return report.String()
}

func TestWaitIsReportedByTestAndStepOnlyWhileItIsPending(t *testing.T) {
	line := "pending wait: " + t.Name() + ": the release closes\n"
	release := make(chan struct{})
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		AwaitClosed(t, "the release closes", release)
	}()
	WaitFor(t, "the wait is listed", func() bool { return strings.Contains(pendingWaitReport(), line) })
	close(release)
	<-returned
	if report := pendingWaitReport(); strings.Contains(report, line) {
		t.Fatalf("finished wait still listed:\n%s", report)
	}
}

func TestWaitForReturnsOnceTheConditionHolds(t *testing.T) {
	var polls atomic.Int32
	WaitFor(t, "the third poll", func() bool { return polls.Add(1) == 3 })
	if got := polls.Load(); got != 3 {
		t.Fatalf("polls = %d, want 3", got)
	}
}

func TestReceiveReturnsTheSentValue(t *testing.T) {
	values := make(chan int, 1)
	values <- 7
	if got := Receive(t, "the value arrives", values); got != 7 {
		t.Fatalf("Receive = %d, want 7", got)
	}
}

type waitContext struct {
	testing.TB
	ctx context.Context
}

func (w waitContext) Context() context.Context { return w.ctx }

func TestWaitForStart(t *testing.T) {
	started := make(chan struct{})
	settled := make(chan error, 1)
	failed := errors.New("admission refused")
	settled <- failed
	if err := WaitForStart(t, "admission", started, settled); !errors.Is(err, failed) {
		t.Fatalf("lost producer failure: %v", err)
	}
	settled <- nil
	if err := WaitForStart(t, "admission", started, settled); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("unexpected result for skipped work: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := WaitForStart(waitContext{t, ctx}, "admission", started, settled); !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected cancellation result: %v", err)
	}
	release := make(chan struct{})
	go func() {
		close(started)
		<-release
		settled <- failed
	}()
	err := WaitForStart(t, "admission", started, settled)
	close(release)
	FailErr(t, "start", err)
	if got := Receive(t, "completion", settled); !errors.Is(got, failed) {
		t.Fatalf("lost completion after start: %v", got)
	}
}
