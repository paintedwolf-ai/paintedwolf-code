package tools_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestAwaitClosingWindows(t *testing.T) {
	never := make(chan struct{})
	settled := make(chan struct{})
	close(settled)
	running := sourceledger.SessionWindow{ID: "running", Settled: never}
	closing := sourceledger.SessionWindow{ID: "closing", Closing: true, Settled: never}
	done := sourceledger.SessionWindow{ID: "done", Closing: true, Settled: settled}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	for name, run := range map[string]func(){
		"a running window is never waited on": func() {
			tools.AwaitClosingWindows(t.Context(), []sourceledger.SessionWindow{running, done}, time.Hour)
		},
		"a window that stays closing costs the budget": func() {
			tools.AwaitClosingWindows(t.Context(), []sourceledger.SessionWindow{closing}, 0)
		},
		"the caller's context ends the wait": func() {
			tools.AwaitClosingWindows(canceled, []sourceledger.SessionWindow{closing}, time.Hour)
		},
	} {
		t.Run(name, func(t *testing.T) {
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				run()
			}()
			testutil.AwaitClosed(t, name, returned)
		})
	}

	t.Run("two closing windows share one budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const budget = 10 * time.Second
			first := make(chan struct{})
			second := make(chan struct{})
			go func() {
				time.Sleep(6 * time.Second)
				close(first)
			}()
			start := time.Now()
			tools.AwaitClosingWindows(t.Context(), []sourceledger.SessionWindow{
				{ID: "first", Closing: true, Settled: first},
				{ID: "second", Closing: true, Settled: second},
			}, budget)
			elapsed := time.Since(start)
			select {
			case <-first:
			default:
				t.Fatal("returned before the first closing window settled")
			}
			if elapsed != budget {
				t.Fatalf("shared budget wait = %v, want %v", elapsed, budget)
			}
		})
	})
}
