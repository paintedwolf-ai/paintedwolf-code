package webresearch

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWarmingCapsLoadsScheduledProbeBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefs.yaml")
	testutil.FailErr(t, "write warming caps", os.WriteFile(path, []byte("warming_caps:\n  scheduled_probes: 7\n"), 0o600))

	loaded, openErr := OpenConfigStore(path)
	testutil.FailErr(t, "open web research store", openErr)
	if got := loaded.WarmingCaps().ScheduledProbes; got != 7 {
		t.Fatalf("scheduled probes = %d want 7", got)
	}
}
