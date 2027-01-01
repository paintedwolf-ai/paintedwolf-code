package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/owedresults/owedtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

type reconciledProgramProgress struct {
	store   progress.Store
	closure *progressclosure.Service
}

func (p reconciledProgramProgress) ProgramProgressState(ctx context.Context, id string) (progress.PrerequisiteState, error) {
	snap, err := p.store.Snapshot(ctx, id)
	if err != nil {
		return progress.PrerequisiteState{}, err
	}
	waiting, err := p.closure.Shown(ctx, id)
	if err != nil {
		return progress.PrerequisiteState{}, err
	}
	return progress.PrerequisiteState{
		SessionID:      id,
		RootSessionID:  id,
		Missing:        snap.Missing(),
		OpenSteps:      snap.OpenStepCount(),
		Reconciliation: waiting,
	}, nil
}

func TestComposedMutationRequiresAcknowledgementOfKnownWorkerFinishes(t *testing.T) {
	fixture := newComposedProgramFixture(t)
	store := progress.NewSQLStore(fixture.Database, sessionstore.NewSQL(fixture.Database))
	progresstest.SeedRows(t, store, fixture.Session,
		progress.RowSpec{Label: "Deliver"},
		progress.RowSpec{Label: "Verify"},
	)

	testdbseed.InsertSession(t, fixture.Database, fixture.Session, testdbseed.DefaultProjectID)
	handle := owedtest.Finish(t, fixture.Database, fixture.Session, "fixer", "worker-one").Handle
	closure := progressclosure.New(workerrecords.New(fixture.Database))
	fixture.Runtime.Progress = reconciledProgramProgress{store, closure}

	unseen := callComposedProgram(t, fixture, "printf 'unseen\\n' > unseen.txt")
	if unseen.Status != 0 || unseen.Refusal != nil {
		t.Fatalf("a result nobody was shown refused a mutation: %+v", unseen)
	}
	owedtest.Show(t, fixture.Database, fixture.Session, "message", "worker-one")
	outcome := callComposedProgram(t, fixture, "printf 'payload\\n' > result.txt")
	if outcome.Refusal == nil || outcome.Refusal.Code != "PROGRESS_RECONCILIATION_REQUIRED" {
		t.Fatalf("pending finish admitted mutation: %+v", outcome)
	}
	if _, err := os.Stat(filepath.Join(fixture.Dir, "result.txt")); !os.IsNotExist(err) {
		t.Fatalf("blocked program published a file: %v", err)
	}
	readonly := callComposedProgram(t, fixture, "printf 'inspection\\n'")
	if readonly.Status != 0 || readonly.Stdout != "inspection\n" {
		t.Fatalf("finish obligation blocked read-only work: %+v", readonly)
	}

	result, err := store.Apply(t.Context(), fixture.Session, progress.Mutation{
		AcknowledgeResults: []string{handle},
	}, progress.ApplyOptions{PrincipalID: fixture.Session, Reconciler: closure})
	testutil.FailErr(t, "acknowledge reviewed finish", err)
	if result.ReconciliationStatus != "acknowledged" || result.Updated {
		t.Fatalf("acknowledgement rewrote pending work: %+v", result)
	}
	outcome = callComposedProgram(t, fixture, "printf 'payload\\n' > result.txt")
	if outcome.Status != 0 || outcome.Refusal != nil {
		t.Fatalf("acknowledged mutation refused: %+v", outcome)
	}
	contents, err := os.ReadFile(filepath.Join(fixture.Dir, "result.txt"))
	testutil.FailErr(t, "read committed native write", err)
	if string(contents) != "payload\n" {
		t.Fatalf("native write contents: %q", contents)
	}
}
