package tools

import (
	"sync"
	"sync/atomic"
	"testing"
)

// Steps that run together ask one question between them, and the next call
// starts without an answer.
func TestStepsOfACallShareOneListingAnswer(t *testing.T) {
	var call ToolContext
	call.BeginInvocation()
	var questions, listed atomic.Int32
	ask := func(approved bool) (bool, error) {
		if !approved {
			questions.Add(1)
		}
		listed.Add(1)
		return !approved, nil
	}
	steps := func() {
		var wait sync.WaitGroup
		for range 8 {
			step := call
			step.BeginInvocation()
			step.InheritHostObservation(call)
			wait.Go(func() {
				if err := step.Execution.HostListing.Review(t.Context(), ask); err != nil {
					t.Error(err)
				}
			})
		}
		wait.Wait()
	}
	steps()
	if questions.Load() != 1 || listed.Load() != 8 {
		t.Fatalf("%d questions for %d listings, want 1 for 8", questions.Load(), listed.Load())
	}
	call.BeginInvocation()
	steps()
	if questions.Load() != 2 {
		t.Fatalf("%d questions over two calls, want 2", questions.Load())
	}
}
