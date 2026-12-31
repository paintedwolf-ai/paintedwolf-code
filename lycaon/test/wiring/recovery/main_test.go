package recovery

import (
	"os"
	"testing"

	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestMain(m *testing.M) {
	// The sweeps kill whole processes, which a race build only makes slower.
	testutil.SelectRaceTests("TestPromptSettledPrefixRequiresStoredMinimum")
	gittestsetup.Enable()
	os.Exit(wiring.Main(m))
}
