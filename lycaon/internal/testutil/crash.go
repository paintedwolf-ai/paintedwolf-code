package testutil

import (
	"errors"
	"testing"
)

// ErrCrash is the panic value of a simulated process death.
var ErrCrash = errors.New("simulated crash")

// CrashDuring stops fn where it panicked with ErrCrash, so nothing after that
// point runs, as in a process death.
func CrashDuring(t testing.TB, fn func()) {
	t.Helper()
	defer func() {
		if err, ok := recover().(error); !ok || !errors.Is(err, ErrCrash) {
			t.Fatalf("expected a simulated crash, got %v", err)
		}
	}()
	fn()
}
