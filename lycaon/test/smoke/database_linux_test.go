//go:build integration

package smoke_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/smoke/internal/databasejourney"
)

// Use the same confined development server, document owner and scheduler
// as TestLycaonServeSmoke. This probe does not certify a release artifact.
func TestSessionDatabaseSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("serve fixture requires a full build")
	}
	databasejourney.Run(t, "smoke_journey.py", sharedServeBin, t.TempDir())
}
