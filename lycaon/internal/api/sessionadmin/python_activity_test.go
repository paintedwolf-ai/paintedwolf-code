package sessionadmin

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type persistedPythonReceiptReader struct {
	store *portablepython.FileReceiptStore
}

func (r persistedPythonReceiptReader) PythonDenProjection(id string, scope pythonevidence.ViewerScope) (pythonevidence.PythonActivityProjection, error) {
	return r.store.ProjectPersistedForDen(id, scope)
}

func (r persistedPythonReceiptReader) PythonPersistedAdmissions(id string, scope pythonevidence.ViewerScope) ([]pythonevidence.LedgerAdmission, error) {
	return r.store.LoadAdmissionsForScope(id, scope)
}

func (r persistedPythonReceiptReader) ReadPythonRetainedOutput(ctx context.Context, scope pythonevidence.ViewerScope, id string) ([]byte, error) {
	return r.store.ReadRetainedBytes(ctx, scope, id, nil)
}

func TestPythonProgramReceiptChecksSessionAndProjectsPersistedEffects(t *testing.T) {
	ctx := t.Context()
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	p, err := projecttest.CreateWithRoot(ctx, deps.Projects, t.TempDir())
	testutil.FailErr(t, "create receipt project", err)
	sessions := deps.Store.Sessions
	parent, err := sessions.CreateWithStatus(ctx, wire.CreateSessionRequest{ProjectID: p.ID}, p.ID, wire.SessionStatusIdle)
	testutil.FailErr(t, "create root session", err)
	worker, err := sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: "implement"})
	testutil.FailErr(t, "create receipt worker", err)
	sibling, err := sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: worker.AgentType})
	testutil.FailErr(t, "create same-role sibling worker", err)

	store, err := portablepython.NewFileReceiptStore(t.TempDir())
	testutil.FailErr(t, "create receipt store", err)
	seedPythonProgramReceipts(t, store, worker)

	transcript := &Transcript{
		SessionStore: sessions, Invocations: deps.Invocations, PythonEvidence: persistedPythonReceiptReader{store: store},
		responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)},
	}
	router := chi.NewRouter()
	router.Get("/v1/sessions/{id}/program-receipts/{program_id}", transcript.HandleGetCommandProgramReceipt)
	request := func(session, program string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+session+"/program-receipts/"+program, nil))
		return rec
	}
	for _, tc := range []struct {
		session, program string
		code             wire.ApiErrorCode
	}{
		{sibling.ID, "python-complete", wire.ApiErrorCodePythonActivityNotVisible},
		{parent.ID, "python-complete", wire.ApiErrorCodePythonActivityNotVisible},
		{worker.ID, "unknown-program", wire.ApiErrorCodeCommandProgramNotFound},
		{worker.ID, "python-ambiguous", wire.ApiErrorCodePythonActivityAmbiguous},
	} {
		assertSessionRefusal(t, request(tc.session, tc.program), tc.code)
	}
	assertPythonProgramReceipt(t, request(worker.ID, "python-complete"), wire.CommandProgramStateCompleted)
	assertPythonProgramReceipt(t, request(worker.ID, "python-stopped"), wire.CommandProgramStateInterrupted)

	testutil.FailErr(t, "corrupt admission receipt for the parser negative control",
		os.WriteFile(filepath.Join(store.Dir(), "admissions.jsonl"), []byte("{broken\n"), 0o600))
	if rec := request(worker.ID, "python-complete"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("unreadable admissions yielded an incomplete receipt: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func seedPythonProgramReceipts(t *testing.T, store *portablepython.FileReceiptStore, session *wire.Session) {
	t.Helper()
	ctx := t.Context()
	execution := pythonevidence.ExecutionRecord{
		ExecutionID: "python-complete", CallID: "call-1", SessionID: session.ID,
		Actor: session.AgentType, View: string(wire.SourceWorkspaceKindProject), CleanCompletion: true,
	}
	testutil.FailErr(t, "persist completed Python execution", store.PersistExecution(ctx, execution))
	pub := pythonevidence.LedgerPublication{
		ParentOperationID: "open-1",
		Record: pythondocuments.PublicationRecord{
			ExecutionID: execution.ExecutionID, OperationID: "commit-1", Operation: "create",
			Target:            pythonruntime.CanonicalTarget{RelPath: "report.txt"},
			CommittedRevision: &pythondocuments.DocumentRevision{DiskSHA256: "rev-1"},
		},
		Attribution: pythonevidence.WriteAttribution{
			HostPublicationID: "publication-1", AttributionKind: pythonevidence.AttributionPythonWorkspacePublication,
		},
	}
	testutil.FailErr(t, "persist Python publication", store.PersistPublication(ctx, pub))
	admission := pythonadmission.AdmissionRecord{
		ExecutionID: execution.ExecutionID, OperationID: "open-1", Actor: execution.Actor,
		View: execution.View, Family: pythonruntime.EffectFilesystemWrite, Operation: "open",
		Decision: pythonruntime.DecisionAllow, Outcome: &pythonruntime.OperationOutcome{Succeeded: true},
	}
	testutil.FailErr(t, "persist admitted operation", store.PersistAdmission(ctx, pythonevidence.LedgerAdmission{
		ParentOperationID: execution.CallID, Record: admission,
	}))

	execution.ExecutionID = "python-stopped"
	execution.CleanCompletion = false
	execution.ExitCode = 1
	execution.Stop = &pythonruntime.TerminalStop{Code: policycode.CommandEffectNotAllowed}
	testutil.FailErr(t, "persist stopped Python execution", store.PersistExecution(ctx, execution))
	admission.ExecutionID = execution.ExecutionID
	admission.OperationID = "refused-open"
	admission.AuthoritativeTarget.RelPath = "restricted.txt"
	admission.Decision = pythonruntime.DecisionStop
	admission.StopCode = policycode.CommandEffectNotAllowed
	admission.Outcome = nil
	testutil.FailErr(t, "persist refused operation", store.PersistAdmission(ctx, pythonevidence.LedgerAdmission{
		ParentOperationID: execution.CallID, Record: admission,
	}))

	execution.ExecutionID = "python-ambiguous"
	testutil.FailErr(t, "persist legacy execution", store.PersistExecution(ctx, execution))
	execution.SessionID = "other-session"
	testutil.FailErr(t, "persist same execution ID in a different session", store.PersistExecution(ctx, execution))
}

func assertPythonProgramReceipt(t *testing.T, rec *httptest.ResponseRecorder, state wire.CommandProgramState) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("Python program receipt status=%d body=%s", rec.Code, rec.Body.String())
	}
	var page wire.CommandProgramReceiptPage
	testutil.FailErr(t, "decode Python program receipt", json.Unmarshal(rec.Body.Bytes(), &page))
	if page.Program.State != state || page.Program.StatusCode == nil || len(page.Activities) != 1 || len(page.Executions) != 1 {
		t.Fatalf("incomplete Python receipt: %+v", page)
	}
	event := page.Activities[0]
	execution := page.Executions[0]
	if execution.Owner != "python" || execution.ParentExecutionID != "call-1" || execution.ProgramID != page.Program.ID {
		t.Fatalf("Python execution lost its causal identity: %+v", execution)
	}
	if !slices.Contains(wire.AllCommandActivityStateValues(), event.State) ||
		!slices.Contains(wire.AllCommandExecutionStateValues(), execution.State) ||
		!slices.Contains(wire.AllCommandProgramProgressStateValues(), page.Program.ProgressState) {
		t.Fatalf("Python receipt carries an undeclared state: %+v", page)
	}
	if state == wire.CommandProgramStateCompleted {
		if event.Phase != wire.CommandActivityPhaseMutate || *page.Program.StatusCode != 0 || event.ID != "publication-1" || event.Subject != "report.txt" ||
			!execution.OwnerStarted || !execution.OwnerInvoked || event.CompletedEffects != 1 {
			t.Fatalf("expected a committed publication and observed owner: %+v", page)
		}
	} else if event.Phase != "" || *page.Program.StatusCode != 1 || page.Program.StopCode != policycode.CommandEffectNotAllowed.String() ||
		event.ID != "refused-open" || event.Subject != "restricted.txt" || execution.OwnerStarted || execution.OwnerInvoked {
		t.Fatalf("refused operation reported host activity or lost its refusal: %+v", page)
	}
}
