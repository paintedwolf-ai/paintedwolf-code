// Package admissiontest activates the host's confinement policy for a test.
package admissiontest

import (
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/internal/admissionstate"
)

var (
	mu      sync.Mutex
	holders int
	before  bool
)

// Enable keeps the policy active until the last of the tests that hold it ends.
func Enable(t testing.TB) {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	if holders == 0 {
		before = admissionstate.ProcessEnabled.Load()
	}
	holders++
	admissionstate.ProcessEnabled.Store(true)
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if holders--; holders == 0 {
			admissionstate.ProcessEnabled.Store(before)
		}
	})
}

// Require keeps the policy active like Enable and ends the test unless programs
// really start inside the sandbox. A process without the policy runs them
// unconfined, and confine.RequireApplied accepts that.
func Require(t *testing.T) {
	t.Helper()
	Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	if !confine.Enforcing() {
		t.Fatal("this test needs the sandbox, and programs would start without it")
	}
}
