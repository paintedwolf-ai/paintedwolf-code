package history

import (
	"context"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSynthesisRunnerBoundsStalledWorkAndCancelsWithoutJoining(t *testing.T) {
	runner := NewSynthesisRunner()
	release := make(chan struct{})
	type startedJob struct {
		key string
		ctx context.Context
	}
	started := make(chan startedJob, synthesisConcurrency)

	// Start slot 0 first and verify duplicate admission is rejected even while
	// spare concurrency slots remain available.
	if !runner.Start(t.Context(), "0", func(ctx context.Context) {
		started <- startedJob{key: "0", ctx: ctx}
		<-release
	}) {
		t.Fatal("initial slot declined")
	}
	if runner.Start(t.Context(), "0", func(context.Context) { t.Error("duplicate work ran with spare slots") }) {
		t.Fatal("duplicate synthesis admission with spare slots")
	}

	for i := 1; i < synthesisConcurrency; i++ {
		key := fmt.Sprint(i)
		if !runner.Start(t.Context(), key, func(ctx context.Context) {
			started <- startedJob{key: key, ctx: ctx}
			<-release
		}) {
			t.Fatalf("available slot %s declined", key)
		}
	}

	ctxs := make(map[string]context.Context, synthesisConcurrency)
	for range synthesisConcurrency {
		job := testutil.Receive(t, "synthesis job starts", started)
		ctxs[job.key] = job.ctx
	}
	if runner.Start(t.Context(), "excess", func(context.Context) { t.Error("excess work ran") }) {
		t.Fatal("unbounded synthesis admission")
	}

	// Cancel only session "0" before Stop: its context must cancel immediately
	// without joining, while every peer session stays live.
	runner.Cancel("0")
	testutil.AwaitClosed(t, "session 0 synthesis context cancels", ctxs["0"].Done())
	for key, ctx := range ctxs {
		if key == "0" {
			continue
		}
		if err := ctx.Err(); err != nil {
			t.Fatalf("peer session %q was canceled by Cancel(\"0\"): %v", key, err)
		}
	}

	runner.Stop()
	for key, ctx := range ctxs {
		testutil.AwaitClosed(t, fmt.Sprintf("session %s synthesis context cancels on stop", key), ctx.Done())
	}
	if runner.Start(t.Context(), "after stop", func(context.Context) { t.Error("sealed work ran") }) {
		t.Fatal("admitted work after stop")
	}
	close(release)
	testutil.FailErr(t, "drain synthesis", runner.WaitContext(t.Context()))
}

func TestSynthesisRunnerReleasesCompletedSlots(t *testing.T) {
	runner := NewSynthesisRunner()
	if runner.Start(t.Context(), "", func(context.Context) {}) || runner.Start(t.Context(), "nil", nil) {
		t.Fatal("invalid synthesis admitted")
	}
	if !runner.Start(t.Context(), "one", func(context.Context) {}) {
		t.Fatal("first job declined")
	}
	testutil.FailErr(t, "first synthesis", runner.WaitContext(t.Context()))
	if !runner.Start(t.Context(), "one", func(context.Context) {}) {
		t.Fatal("completed slot was retained")
	}
	testutil.FailErr(t, "second synthesis", runner.WaitContext(t.Context()))
	runner.Stop()
	if runner.Start(t.Context(), "sealed", func(context.Context) {}) {
		t.Fatal("sealed runner admitted work")
	}
}

func TestSynthesisRunnerRetainsOnlyTheLatestSuccessor(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprint(cancel), func(t *testing.T) {
			runner := NewSynthesisRunner()
			release := make(chan struct{})
			if !runner.Start(t.Context(), "session", func(context.Context) { <-release }) {
				t.Fatal("first synthesis declined")
			}
			runs := 0
			runner.StartLatest(t.Context(), "session", func(context.Context) { t.Error("superseded job ran") })
			runner.StartLatest(t.Context(), "session", func(context.Context) { runs++ })
			if cancel {
				runner.Cancel("session")
			}
			close(release)
			testutil.FailErr(t, "drain synthesis and any successor", runner.WaitContext(t.Context()))
			want := 1
			if cancel {
				want = 0
			}
			if runs != want {
				t.Fatalf("latest job ran %d times, want %d", runs, want)
			}
		})
	}
}
