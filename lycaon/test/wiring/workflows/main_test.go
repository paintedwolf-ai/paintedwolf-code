package workflows

import (
	"fmt"
	"os"
	"strings"
	"testing"

	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestMain(m *testing.M) {
	testutil.SelectRaceTests(
		"TestCoordinatorParallelWorkersReplaySiblingNotes",
		"TestCoordinatorParallelWorkersReplayRootSessionKeyParity",
		"TestCoordinatorParallelWorkersReplayLineShiftAtomicRejection",
		"TestCoordinatorParallelWorkersReplayPriorRunFindingsExcluded",
		"TestCoordinatorParallelTaskCapMixedAgents",
		"TestCoordinatorTaskScopeDispatchReadFanOutParallelWriteAllowed",
		"TestWorkflowVersionDualRun_Concurrent100And200Isolation",
	)
	gittestsetup.Enable()
	os.Exit(wiring.Main(m))
}

func TestSelectRaceTestsRejectsUnknownTestName(t *testing.T) {
	const retired = "TestCoordinatorParallelWorkersReplayOverlayPathReadForbidden"
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		testutil.SelectRaceTests(retired)
	}()
	if recovered == nil {
		t.Fatalf("SelectRaceTests(%q) succeeded; want panic for missing top-level test", retired)
	}
	if !strings.Contains(fmt.Sprint(recovered), retired) {
		t.Fatalf("SelectRaceTests(%q) panic = %v, want missing test name", retired, recovered)
	}
}
