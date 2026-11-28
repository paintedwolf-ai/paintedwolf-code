package wiring

import (
	"os"
	"testing"

	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMain(m *testing.M) {
	enterCrashPhaseTestMain()
	testutil.SelectRaceTests(
		"TestContentApplyHoldsEveryContentMutatingTool",
	)
	gittestsetup.Enable()
	os.Exit(Main(m))
}
