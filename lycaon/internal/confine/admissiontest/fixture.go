// Package admissiontest activates the host's confinement policy for a test.
package admissiontest

import (
	"sync"
	"testing"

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
