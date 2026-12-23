package conditions_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// failingReads fails every host read a condition can make and notes that one
// was made.
type failingReads struct{ read bool }

var errReadFailed = errors.New("injected read failure")

func (f *failingReads) fail() error {
	f.read = true
	return errReadFailed
}

func (f *failingReads) LatestEvidence(context.Context, string, string, string, evidence.GateType, inspector.EvidenceScope) (*evidence.Record, error) {
	return nil, f.fail()
}

func (f *failingReads) FindInFlightForSessionSnapshot(context.Context, string, string, []api.ScanCategory, []string) (*api.CodeScan, error) {
	return nil, f.fail()
}

func (f *failingReads) LatestCompleteForSessionSnapshot(context.Context, string, string, []api.ScanCategory) (*api.CodeScan, error) {
	return nil, f.fail()
}

func (f *failingReads) LatestRequiredScanForSession(context.Context, string) (*api.CodeScan, error) {
	return nil, f.fail()
}

func (f *failingReads) SourceSnapshotID(context.Context, string) (string, error) {
	return "", f.fail()
}

func (f *failingReads) Status(context.Context, string, string) (api.WorkflowRunObligation, error) {
	return api.WorkflowRunObligation{}, f.fail()
}

// A condition whose host read fails reports the failure. Reading it as false
// would show unfinished work, and reading it as true would open a gate.
func TestConditionsReportFailedReads(t *testing.T) {
	reads := &failingReads{}
	session := func(context.Context, string) (bool, error) { return false, reads.fail() }
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		SessionWorkIDs:      func(context.Context, string) ([]string, error) { return nil, reads.fail() },
		Evidence:            reads,
		GroundingBlocked:    session,
		DoomLoopExceeded:    session,
		PlanCloseout:        session,
		SourceVerifyPassed:  session,
		DeliveryReported:    func(context.Context, string, string, string) (bool, error) { return false, reads.fail() },
		ScanLedger:          reads,
		SourceSnapshots:     reads,
		ObligationResolvers: map[string]conditions.ObligationStatusReader{"scan": reads},
		ApprovalDenied:      session,
		WorkerCycleIdle:     func(string, string, string) (bool, error) { return false, reads.fail() },
		ChildRunStatus:      func(context.Context, string) (string, error) { return "", reads.fail() },
		BlueprintContent:    func(context.Context, string, string) (string, error) { return "", reads.fail() },
	})
	testutil.FailErr(t, "build conditions", err)
	names := reg.ExactNames()
	for _, prefix := range reg.ParameterizedPrefixes() {
		argument := "review"
		if prefix == conditions.ObligationGatePrefix {
			argument = "scan"
		}
		names = append(names, prefix+argument)
	}
	reached := 0
	for _, name := range names {
		reads.read = false
		held, err := reg.Evaluate(name, conditions.EvalContext{
			Ctx: t.Context(), SessionID: "session", ProjectID: "project", ProjectDir: t.TempDir(),
			BlueprintPath: "plan.md", WorkflowRunID: "run", Phase: "work",
			Vars: map[string]any{
				"worker_cycle":   map[string]any{"evaluating": true, "summary_status": string(api.WorkerSummaryStatusComplete)},
				"human_approval": map[string]any{"issued": true, "ready": true, "blueprint_path": "plan.md", "blueprint_hash": "hash"},
			},
		})
		if !reads.read {
			continue
		}
		reached++
		if held || !errors.Is(err, errReadFailed) {
			t.Errorf("%s = %v, %v after its read failed", name, held, err)
		}
	}
	if reached == 0 {
		t.Fatal("no condition read anything")
	}
}
