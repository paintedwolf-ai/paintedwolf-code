package repochangetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSuiteCleanupCancelsBlockedReleaseAtSharedDeadline(t *testing.T) {
	t.Parallel()

	started := time.Now().Add(-time.Second)
	wantDeadline := started
	var seenDeadline time.Time
	var hadDeadline bool

	cleanup := suiteCleanup(started, func(ctx context.Context) error {
		seenDeadline, hadDeadline = ctx.Deadline()
		<-ctx.Done()
		return ctx.Err()
	}, func(time.Time) (time.Time, bool) {
		return wantDeadline, true
	})

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		cleanup()
	}()

	if !hadDeadline || !seenDeadline.Equal(wantDeadline) {
		t.Fatalf("release context deadline = %v (%v), want %v (true)", seenDeadline, hadDeadline, wantDeadline)
	}
	msg := fmt.Sprint(recovered)
	if !strings.Contains(msg, "release repository-change suite after") || !strings.Contains(msg, context.DeadlineExceeded.Error()) {
		t.Fatalf("blocked suite cleanup panic = %q, want elapsed/deadline diagnostic with %q", msg, context.DeadlineExceeded.Error())
	}
}

func TestSuiteCleanupCompletesNormallyUnderSharedDeadline(t *testing.T) {
	t.Parallel()

	started := time.Now()
	wantDeadline := started.Add(time.Minute)
	var called bool
	var seenDeadline time.Time

	cleanup := suiteCleanup(started, func(ctx context.Context) error {
		called = true
		seenDeadline, _ = ctx.Deadline()
		return nil
	}, func(time.Time) (time.Time, bool) {
		return wantDeadline, true
	})

	cleanup()
	if !called {
		t.Fatal("suite cleanup did not call release")
	}
	if !seenDeadline.Equal(wantDeadline) {
		t.Fatalf("release context deadline = %v, want %v", seenDeadline, wantDeadline)
	}
}

func TestSuiteCleanupRunsUnboundedWithoutSharedDeadline(t *testing.T) {
	t.Parallel()

	var hadDeadline bool
	cleanup := suiteCleanup(time.Now(), func(ctx context.Context) error {
		_, hadDeadline = ctx.Deadline()
		return nil
	}, func(time.Time) (time.Time, bool) {
		return time.Time{}, false
	})

	cleanup()
	if hadDeadline {
		t.Fatal("unbounded suite cleanup attached a deadline")
	}

	wantErr := errors.New("shutdown failed")
	failCleanup := suiteCleanup(time.Now(), func(context.Context) error {
		return wantErr
	}, func(time.Time) (time.Time, bool) {
		return time.Time{}, false
	})
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		failCleanup()
	}()
	if !strings.Contains(fmt.Sprint(recovered), wantErr.Error()) {
		t.Fatalf("unbounded failure panic = %q, want substring %q", fmt.Sprint(recovered), wantErr.Error())
	}
}
