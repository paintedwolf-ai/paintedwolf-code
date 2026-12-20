package programtest

import (
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// PendingCall lets a test wait for a step that only a live command can reach.
type PendingCall <-chan callResult

type callResult struct {
	content string
	err     error
}

// StartCall runs a command concurrently with its test. Closing done also wakes
// the test if a fixture assertion exits the calling goroutine.
func (f *Fixture) StartCall(t testing.TB, source string) PendingCall {
	t.Helper()
	done := make(chan callResult, 1)
	go func() {
		defer close(done)
		content, err := f.Call(t, t.Context(), source)
		done <- callResult{content, err}
	}()
	return done
}

func (done PendingCall) Result(t testing.TB) (string, error) {
	t.Helper()
	result := testutil.Receive(t, "program result", done)
	return result.content, result.err
}

// BeforeReturn waits for a signal from a command held at a test barrier.
func BeforeReturn[T any](t testing.TB, done PendingCall, step string, signal <-chan T) T {
	t.Helper()
	select {
	case v := <-signal:
		return v
	case result := <-done:
		t.Fatalf("program returned before %s: %s, %v", step, result.content, result.err)
	case <-t.Context().Done():
		t.Fatalf("test ended before %s", step)
	}
	var zero T
	return zero
}

func (done PendingCall) waitFor(t testing.TB, step string, ready func() bool) {
	t.Helper()
	testutil.WaitFor(t, step, func() bool {
		select {
		case result := <-done:
			t.Fatalf("program returned before %s: %s, %v", step, result.content, result.err)
		default:
		}
		return ready()
	})
}

func (done PendingCall) AwaitFile(t testing.TB, path string) {
	t.Helper()
	done.waitFor(t, "the launch creates "+path, func() bool {
		_, err := os.Stat(path)
		if os.IsNotExist(err) {
			return false
		}
		testutil.FailErr(t, "stat launch marker", err)
		return true
	})
}
