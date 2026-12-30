package native

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

type partialCaptureResources struct{ *toolcontract.ProgramMemory }

func (q partialCaptureResources) ReserveKept(ctx context.Context, _ tooloutput.KeptPart, n int64) (func(), error) {
	return q.ReserveProgramState(ctx, n)
}

func (q partialCaptureResources) ReserveFreeKept(ctx context.Context, _ tooloutput.KeptPart, n int64) (func(), error) {
	return q.ReserveProgramState(ctx, n)
}

func (q partialCaptureResources) NewKeptHold() tooloutput.KeptHold {
	return testutil.NewKeptHold(q.ReserveKept, q.ReserveFreeKept)
}

func partialEffectsCapture(t *testing.T, recorder *invocation.SQLRecorder, database db.Handle, program, session, project string) invocation.ProgramInputCapture {
	t.Helper()
	quota := partialCaptureResources{programDoorMemory(t)}
	outputs, err := invocation.NewProgramOutputRetention(t.Context(), recorder, blobstore.Store{Root: t.TempDir()}, session, "", quota)
	testutil.FailErr(t, "admit input lifetime", err)
	t.Cleanup(func() {
		if quota.InUse() != (toolcontract.ProgramMemoryUsage{}) {
			t.Fatalf("capture fixture leaked resources: %+v", quota.InUse())
		}
	})
	return invocation.ProgramInputCapture{Outputs: outputs, State: quota, Projector: captureprojection.New(&secretmatch.Matcher{}, nil), ProgramID: program, Scope: captureprojection.Scope{RootSessionID: session, SessionID: session, ProjectID: project}, Screening: captureprojection.StreamOptions{WorkingMemory: quota, Bounds: secretmatch.StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 30}}, MaximumNodes: 1024, MaximumDepth: 64}
}
