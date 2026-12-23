package portablepython_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

func TestFileReceiptStoreAmbiguousLegacyIDsFailClosedAndPropagateErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := portablepython.NewFileReceiptStore(dir)
	if err != nil {
		t.Fatalf("NewFileReceiptStore: %v", err)
	}

	// Seed two distinct scopes that share a legacy duplicate execution ID ("py-exec-1").
	if err := store.PersistExecution(ctx, pythonevidence.ExecutionRecord{
		ExecutionID: "py-exec-1",
		CallID:      "call-a",
		SessionID:   "sess-a",
		Actor:       "implement",
		View:        "project",
	}); err != nil {
		t.Fatalf("persist exec A: %v", err)
	}
	if err := store.PersistExecution(ctx, pythonevidence.ExecutionRecord{
		ExecutionID: "py-exec-1",
		CallID:      "call-b",
		SessionID:   "sess-b",
		Actor:       "implement",
		View:        "project",
	}); err != nil {
		t.Fatalf("persist exec B: %v", err)
	}

	scopeA := pythonevidence.ViewerScope{Role: pythonevidence.RoleCoordinator, SessionID: "sess-a", Actor: "implement", View: "project"}
	scopeB := pythonevidence.ViewerScope{Role: pythonevidence.RoleCoordinator, SessionID: "sess-b", Actor: "implement", View: "project"}

	for _, sc := range []pythonevidence.ViewerScope{scopeA, scopeB} {
		if _, err := store.ProjectPersistedForDen("py-exec-1", sc); !errors.Is(err, portablepython.ErrAmbiguousExecutionID) {
			t.Fatalf("ProjectPersistedForDen(%+v) err = %v, want ErrAmbiguousExecutionID", sc, err)
		}
		if _, err := store.LoadAdmissionsForScope("py-exec-1", sc); !errors.Is(err, portablepython.ErrAmbiguousExecutionID) {
			t.Fatalf("LoadAdmissionsForScope(%+v) err = %v, want ErrAmbiguousExecutionID", sc, err)
		}
	}

	// Seed a clean unique execution, then corrupt admissions.jsonl and verify
	// errors are propagated rather than returning an incomplete projection.
	if err := store.PersistExecution(ctx, pythonevidence.ExecutionRecord{
		ExecutionID:     "py-exec-unique",
		CallID:          "call-u",
		SessionID:       "sess-a",
		Actor:           "implement",
		View:            "project",
		CleanCompletion: true,
	}); err != nil {
		t.Fatalf("persist unique exec: %v", err)
	}
	if err := store.PersistAdmission(ctx, pythonevidence.LedgerAdmission{
		ParentOperationID: "call-u",
		Record: pythonadmission.AdmissionRecord{
			ExecutionID: "py-exec-unique",
			OperationID: "op-1",
			Actor:       "implement",
			View:        "project",
			Family:      pythonruntime.EffectFilesystemRead,
			Operation:   "open",
			Decision:    pythonruntime.DecisionAllow,
		},
	}); err != nil {
		t.Fatalf("persist valid admission: %v", err)
	}

	// Unauthorized scope is denied before reading admissions.
	if _, err := store.LoadAdmissionsForScope("py-exec-unique", scopeB); !errors.Is(err, pythonevidence.ErrAccessDenied) {
		t.Fatalf("unauthorized LoadAdmissionsForScope err = %v, want ErrAccessDenied", err)
	}

	// Corrupt admissions.jsonl -> both ProjectPersistedForDen and LoadAdmissionsForScope must error.
	f, err := os.OpenFile(filepath.Join(dir, "admissions.jsonl"), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open admissions.jsonl: %v", err)
	}
	_, _ = f.WriteString("{corrupt\n")
	_ = f.Close()

	if _, err := store.ProjectPersistedForDen("py-exec-unique", scopeA); err == nil {
		t.Fatal("expected ProjectPersistedForDen to propagate corrupted admissions.jsonl error")
	}
	if _, err := store.LoadAdmissionsForScope("py-exec-unique", scopeA); err == nil {
		t.Fatal("expected LoadAdmissionsForScope to propagate corrupted admissions.jsonl error")
	}
}

func TestFileReceiptStoreReopensScopedActivity(t *testing.T) {
	dir := t.TempDir()
	store, err := portablepython.NewFileReceiptStore(dir)
	testutil.FailErr(t, "create receipt store", err)
	execution := pythonevidence.ExecutionRecord{
		ExecutionID: "python-1", CallID: "call-1",
		SessionID: "session-1", CheckoutID: "checkout-1", Actor: "implement", View: "project",
	}
	seedScopedActivity(t, store, execution)
	reopened, err := portablepython.NewFileReceiptStore(store.Dir())
	testutil.FailErr(t, "reopen receipt store", err)
	executions, err := reopened.LoadExecutions()
	testutil.FailErr(t, "load completed executions", err)
	if len(executions) != 2 || executions[0].ExecutionID != execution.ExecutionID ||
		!executions[0].CleanCompletion || executions[1].ExecutionID != "python-2" {
		t.Fatalf("reopened executions did not retain first-seen order and final state: %+v", executions)
	}
	scope := pythonevidence.ViewerScope{
		Role: pythonevidence.RoleWorker, SessionID: execution.SessionID, CheckoutID: execution.CheckoutID,
		Actor: execution.Actor, View: execution.View,
	}
	admissions, err := reopened.LoadAdmissionsForScope(execution.ExecutionID, scope)
	testutil.FailErr(t, "load scoped admissions", err)
	if len(admissions) != 1 || admissions[0].Record.OperationID != "own" {
		t.Fatalf("scoped admissions include other actors, views, or executions: %+v", admissions)
	}
	proj, err := reopened.ProjectPersistedForDen(execution.ExecutionID, scope)
	testutil.FailErr(t, "project persisted activity", err)
	if !proj.Visible || !proj.CleanCompletion || len(proj.RefusedChildren) != 1 || len(proj.PublishedDiffs) != 1 ||
		proj.PublishedDiffs[0].HostPublicationID != "publication-1" {
		t.Fatalf("expected one refusal and attributed publication in the committed activity: %+v", proj)
	}
	scope.Role = pythonevidence.RoleReadOnly
	proj, err = reopened.ProjectPersistedForDen(execution.ExecutionID, scope)
	testutil.FailErr(t, "project read-only activity", err)
	if !proj.Visible || !proj.ReadOnlyView || len(proj.PublishedDiffs) != 0 {
		t.Fatalf("read-only projection disclosed a publication: %+v", proj)
	}
	scope.SessionID = "other-session"
	proj, err = reopened.ProjectPersistedForDen(execution.ExecutionID, scope)
	testutil.FailErr(t, "project activity for another session", err)
	if proj.Visible || !proj.RedactedForVisibility || len(proj.RefusedChildren) != 0 || len(proj.PublishedDiffs) != 0 {
		t.Fatalf("another session received activity details: %+v", proj)
	}
}

func seedScopedActivity(t *testing.T, store *portablepython.FileReceiptStore, execution pythonevidence.ExecutionRecord) {
	t.Helper()
	ctx := t.Context()
	testutil.FailErr(t, "persist started execution", store.PersistExecution(ctx, execution))
	testutil.FailErr(t, "persist overlapping execution", store.PersistExecution(ctx, pythonevidence.ExecutionRecord{ExecutionID: "python-2"}))
	execution.CleanCompletion = true
	testutil.FailErr(t, "persist completed execution", store.PersistExecution(ctx, execution))
	for _, row := range []struct{ id, execution, actor, view string }{
		{"own", "python-1", "implement", "project"},
		{"actor", "python-1", "review", "project"},
		{"view", "python-1", "implement", "branch"},
		{"execution", "python-2", "implement", "project"},
	} {
		testutil.FailErr(t, "persist admission "+row.id, store.PersistAdmission(ctx, pythonevidence.LedgerAdmission{
			ParentOperationID: "call-1",
			Record: pythonadmission.AdmissionRecord{
				ExecutionID: row.execution, OperationID: row.id, Actor: row.actor, View: row.view,
				Family: pythonruntime.EffectFilesystemWrite, Operation: "open", Decision: pythonruntime.DecisionDeny,
			},
		}))
	}
	for _, id := range []string{"python-1", "python-2"} {
		publication := pythonevidence.LedgerPublication{
			ParentOperationID: "call-1",
			Record: pythondocuments.PublicationRecord{
				ExecutionID: id, OperationID: "publish", Operation: "create",
				CommittedRevision: &pythondocuments.DocumentRevision{DiskSHA256: "rev-" + id},
			},
			Attribution: pythonevidence.WriteAttribution{
				HostPublicationID: "publication-1", AttributionKind: pythonevidence.AttributionPythonWorkspacePublication,
			},
		}
		testutil.FailErr(t, "persist publication "+id, store.PersistPublication(ctx, publication))
	}
}

func TestFileReceiptStoreReopensScopedRetainedBytes(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "receipts")
	store, err := portablepython.NewFileReceiptStore(dir)
	testutil.FailErr(t, "create receipt store", err)
	blobs := blobstore.Store{Root: root, Dir: "python-output"}
	port := portablepython.NewBlobRetainedStreamPort(blobs)
	const artifactID = "retained-1"
	const body = "screened output after reopening"
	ref, err := port.StoreScreened(ctx, artifactID, tooloutput.Screened(body))
	testutil.FailErr(t, "write retained blob", err)
	artifact := pythonevidence.RetainedArtifactSummary{
		ArtifactID: artifactID, SessionID: "session-1", CheckoutID: "checkout-1",
		Actor: "implement", View: "project", ExecutionID: "python-1", StreamRef: &ref,
	}
	testutil.FailErr(t, "persist retained summary", store.PersistRetainedArtifact(ctx, artifact))
	withoutStream := artifact
	withoutStream.ArtifactID = "legacy-summary"
	withoutStream.StreamRef = nil
	testutil.FailErr(t, "persist legacy summary without a retained stream", store.PersistRetainedArtifact(ctx, withoutStream))
	reopened, err := portablepython.NewFileReceiptStore(dir)
	testutil.FailErr(t, "reopen receipt store", err)
	scope := pythonevidence.ViewerScope{
		Role: pythonevidence.RoleReadOnly, SessionID: artifact.SessionID, CheckoutID: artifact.CheckoutID,
		Actor: artifact.Actor, View: artifact.View,
	}
	got, err := reopened.ReadRetainedBytes(ctx, scope, artifactID, portablepython.NewBlobRetainedStreamPort(blobs))
	testutil.FailErr(t, "read same-session retained output", err)
	if string(got) != body {
		t.Fatalf("reopened retained output = %q, want %q", got, body)
	}
	for _, row := range []struct {
		artifactID string
		port       pythonevidence.RetainedStreamPort
		scope      pythonevidence.ViewerScope
		want       error
	}{
		{artifactID, port, pythonevidence.ViewerScope{}, pythonevidence.ErrIncompleteScope},
		{artifactID, nil, scope, pythonevidence.ErrMissingRetainedStreamPort},
		{"missing", port, scope, pythonevidence.ErrArtifactNotFound},
		{withoutStream.ArtifactID, port, scope, pythonevidence.ErrArtifactNotFound},
		{artifactID, port, pythonevidence.ViewerScope{
			Role: scope.Role, SessionID: "other-session", CheckoutID: scope.CheckoutID, Actor: scope.Actor, View: scope.View,
		}, pythonevidence.ErrAccessDenied},
	} {
		got, err := reopened.ReadRetainedBytes(ctx, row.scope, row.artifactID, row.port)
		if !errors.Is(err, row.want) || got != nil {
			t.Fatalf("retained output check returned bytes=%t, error %v, want %v", got != nil, err, row.want)
		}
	}
	artifact.SessionID = "other-session"
	testutil.FailErr(t, "persist ambiguous legacy artifact", store.PersistRetainedArtifact(ctx, artifact))
	got, err = reopened.ReadRetainedBytes(ctx, scope, artifactID, port)
	if !errors.Is(err, portablepython.ErrAmbiguousExecutionID) || got != nil {
		t.Fatalf("ambiguous retained output check returned bytes=%t, error %v", got != nil, err)
	}
}

func TestFileReceiptStoreReopensHistoricalApprovalLease(t *testing.T) {
	dir := t.TempDir()
	const row = `{"record":{"execution_id":"historical","operation_id":"write","decision":"stop","stop_code":"PYTHON_CANCELLED","approval_lease_id":"old-review"}}`
	testutil.FailErr(t, "seed historical admission", os.WriteFile(filepath.Join(dir, "admissions.jsonl"), []byte(row+"\n"), 0o600))
	store, err := portablepython.NewFileReceiptStore(dir)
	testutil.FailErr(t, "reopen historical receipt store", err)
	admissions, err := store.LoadAdmissions("historical")
	testutil.FailErr(t, "read historical admission", err)
	if len(admissions) != 1 || admissions[0].Record.HistoricalApprovalLeaseID != "old-review" ||
		admissions[0].Record.Decision != pythonruntime.DecisionStop || admissions[0].Record.StopCode != policycode.PythonCancelled {
		t.Fatal("historical admission lost its approval identifier or recorded stop")
	}
}
