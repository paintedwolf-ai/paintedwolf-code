package providerhttp

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

// beforeTests is the count with no test connection open. A count taken inside a
// test can include a connection of an earlier test that is still closing.
var beforeTests resourceguard.ManagedHandles

func TestMain(m *testing.M) {
	beforeTests = resourceguard.CaptureHandles()
	resourceguard.VerifyNoLeaks(m, nil)
}
