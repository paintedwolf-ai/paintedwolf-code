package workers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// recordTurns answers workers from their own script and the coordinator from
// its queue.
type recordTurns struct {
	*workerScriptMock
	coordinator modelcall.LLMClient
}

func (m *recordTurns) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if wiring.SchemaHasTool(req.Tools, "complete_leg") {
		return m.workerScriptMock.Complete(ctx, req)
	}
	return m.coordinator.Complete(ctx, req)
}

func (m *recordTurns) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	if wiring.SchemaHasTool(req.Tools, "complete_leg") {
		return m.workerScriptMock.Stream(ctx, req)
	}
	return m.coordinator.Stream(ctx, req)
}

// coordinatorReads runs one shell command in a turn of the coordinator's own.
func coordinatorReads(t *testing.T, h *wiring.Harness, scripts *wiring.QueuedWorkerScripts, session, read string) command.ProgramOutcome {
	t.Helper()
	call := commandCall(uuid.NewString(), read)
	scripts.Push("coordinator", call)
	_, err := h.Sessions.Manager.Submissions.Prompt(t.Context(), session, "Read the records")
	testutil.FailErr(t, "coordinator turn", err)
	messages, err := h.Store.Transcript.GetMessages(t.Context(), session)
	testutil.FailErr(t, "load transcript", err)
	for _, msg := range messages {
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == call.ID {
			return h.SettledCommandOutcome(t, session, msg.ToolResult.Content)
		}
	}
	t.Fatal("the coordinator's read has no result")
	return command.ProgramOutcome{}
}

func coordinatorRows(t *testing.T, h *wiring.Harness, scripts *wiring.QueuedWorkerScripts, session, read string) []string {
	t.Helper()
	out := coordinatorReads(t, h, scripts, session, read)
	if out.Status != 0 || out.Refusal != nil {
		t.Fatalf("coordinator read ended with %+v", out)
	}
	return strings.Fields(out.Stdout)
}

const reservationsRead = `sqlite3 -readonly "$db/records.db" "SELECT path || '|' || task_id || '|' || leg_label FROM path_reservations"`

// A path one worker holds is shown to its peers and the coordinator under the
// round that holds it, while the peer's paths and reports stay its own. When
// the holds cannot be read, the read fails instead of showing none.
func TestWorkerSeesPeerReservations(t *testing.T) {
	var h *wiring.Harness
	scripts := wiring.NewQueuedWorkerScripts()
	mock := &workerScriptMock{results: map[string]string{}, script: []api.ToolCall{
		commandCall("held", reservationsRead),
		commandCall("own", `sqlite3 -readonly "$db/records.db" "SELECT count(*) FROM worker_paths; SELECT count(*) FROM worker_reports"`),
	}}
	h = wiring.BuildForTest(t, wiring.WithLLMClient(&recordTurns{mock, scripts.Mock(&h)}), wiring.WithoutCoordinatorLoop())
	dir := h.ProjectDir(t, "reservations")
	wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
	parent, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create parent", err)
	wiring.AttachDefaultAmbient(t, h, t.Context(), parent.ID)
	h.SeedProgress(t, t.Context(), parent.ID)

	claim := func(leg string) *api.WorkerTask {
		t.Helper()
		task := api.WorkerTask{ParentSessionID: parent.ID, Prompt: leg, Brief: leg, LegID: leg, AgentType: "implementer", Scope: writeScope()}
		testutil.FailErr(t, "worker defaults", worker.ApplyEnqueueDefaults(&task, project.ProjectScope{ProjectID: parent.ProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig()))
		_, err := h.Workers.Queue.Enqueue(t.Context(), task)
		testutil.FailErr(t, "enqueue "+leg, err)
		claimed, err := h.Workers.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: parent.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: leg})
		testutil.FailErr(t, "claim "+leg, err)
		return claimed
	}
	holder := claim("timer-leg")
	child, err := h.Store.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "implementer", Prompt: "timer-leg"})
	testutil.FailErr(t, "create holder session", err)
	testutil.FailErr(t, "link holder", h.Workers.Queue.SetChildSessionID(t.Context(), holder.ID, child.ID))
	_, err = h.ToolRegistry.Run(t.Context(), "handoff_reserve", map[string]any{"paths": []string{"timer.go"}}, tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: parent.WorkspaceRootID, Label: "root", Path: dir, IsPrimary: true}}, ActiveRootID: parent.WorkspaceRootID},
		Identity: tools.InvocationIdentity{
			SessionID: child.ID, ParentSessionID: parent.ID, HandoffSessionID: parent.ID, HandoffAgentID: holder.ID, WorkerJobID: holder.ID,
		},
	})
	testutil.FailErr(t, "reserve a path", err)

	peer := claim("parser-leg")
	_, err = wiring.WiringWorkerExecutor(h).Execute(t.Context(), *peer, worker.RunContextForTask(*peer, dir))
	testutil.FailErr(t, "run peer", err)

	want := []string{"timer.go|" + holder.ID + "|timer-leg"}
	if got := strings.Fields(h.SettledCommandOutcome(t, peer.ID, mock.results["held"]).Stdout); !slices.Equal(got, want) {
		t.Errorf("peer sees holds %q, want %q", got, want)
	}
	if got := strings.Fields(h.SettledCommandOutcome(t, peer.ID, mock.results["own"]).Stdout); !slices.Equal(got, []string{"0", "0"}) {
		t.Errorf("peer sees worker paths and reports %q before writing any", got)
	}
	if got := coordinatorRows(t, h, scripts, parent.ID, reservationsRead); !slices.Equal(got, want) {
		t.Errorf("coordinator sees holds %q, want %q", got, want)
	}

	_, err = h.DB.ExecContext(t.Context(), "ALTER TABLE call_reservations RENAME TO call_reservations_away")
	testutil.FailErr(t, "make holds unreadable", err)
	out := coordinatorReads(t, h, scripts, parent.ID, reservationsRead)
	_, restore := h.DB.ExecContext(t.Context(), "ALTER TABLE call_reservations_away RENAME TO call_reservations")
	testutil.FailErr(t, "restore holds", restore)
	if out.Status == 0 {
		t.Errorf("unreadable holds were read as none: %+v", out)
	}
}

// A worker a plan recorded is listed before it starts, beside one that has run.
func TestCoordinatorReadsWorkersThatHaveNotStarted(t *testing.T) {
	f := newWorkerFlow(t, "planned")
	f.seed("main.go", "package main\n")
	f.scripts.Push("implementer", writes("main.go", "package main\n\nfunc main() {}\n"), delivers("complete", "Wrote main"))
	f.start("writer", "implementer", "Write main", "main.go")
	f.drain()
	_, err := f.h.Workers.Records.CreateWorker(f.ctx, f.actor, workerrecords.Op{ID: "plan"}, workerrecords.WorkerSpec{
		Name: "planned", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
	})
	testutil.FailErr(t, "record a planned worker", err)
	got := coordinatorRows(t, f.h, f.scripts, f.sess.ID, `sqlite3 -readonly "$db/records.db" "SELECT name FROM workers ORDER BY name"`)
	if !slices.Equal(got, []string{"planned", "writer"}) {
		t.Errorf("workers = %q, want the planned one and the one that ran", got)
	}
}

// Landing a worker's change starts a scan of that change, not a new pass: the
// project's complete pass keeps its roots and stays current while the change's
// scan is pending and after it ends.
func TestLandedChangeLeavesTheCompletePassAsItWas(t *testing.T) {
	f := newWorkerFlow(t, "landed")
	on := true
	testutil.FailErr(t, "enable scanners", f.h.Boards.Snapshot.SecurityScanners.PutGlobal(settings.SecurityScannersUserOverlay{Enabled: &on}))
	registry, ok := f.h.Server.Admin.Scan.Cadence.Registry.(*scantest.MockRegistry)
	if !ok {
		t.Fatalf("scan registry = %T", f.h.Server.Admin.Scan.Cadence.Registry)
	}
	registry.Scanner = &scantest.MockScanner{CategoryList: []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity}}
	f.seed("main.go", "package main\n")
	beta := f.h.ProjectDir(t, "landed-beta")
	testutil.FailErr(t, "seed the other folder", os.WriteFile(filepath.Join(beta, "lib.go"), []byte("package lib\n"), 0o600))
	wiring.AttachDefaultAmbient(t, f.h, f.ctx, f.sess.ID)
	betaID := f.h.AttachProjectRoot(t, f.sess.ProjectID, beta)
	for label, where := range map[string]string{"alpha": "is_primary = 1", "beta": "id = '" + betaID + "'"} {
		_, err := f.h.DB.ExecContext(t.Context(), "UPDATE project_roots SET label = ? WHERE project_id = ? AND "+where, label, f.sess.ProjectID)
		testutil.FailErr(t, "label "+label, err)
	}

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/projects/"+f.sess.ProjectID+"/scans", bytes.NewReader([]byte("{}")))
	request.Header.Set("Authorization", "Bearer "+f.h.APIToken)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	f.h.Server.ServeHTTP(response, request)
	var started api.FullScanResponse
	testutil.FailErr(t, "decode pass", json.Unmarshal(response.Body.Bytes(), &started))
	if response.Code != http.StatusAccepted || len(started.Passes) != 1 {
		t.Fatalf("start pass = %d %s", response.Code, response.Body)
	}
	pass := started.Passes[0].AssessmentID
	f.h.SettleNextScan(t, pass, wiring.FoundIn)
	f.h.SettleNextScan(t, pass, wiring.FoundIn)

	columns := "pass_id || '|' || state || '|' || complete || '|' || required_roots"
	read := `sqlite3 -readonly "$db/alpha.db" "ATTACH '$db/beta.db' AS db1; ` +
		"SELECT " + columns + " FROM scan_passes; SELECT " + columns + " FROM db1.scan_passes; " +
		"SELECT " + columns + ` FROM scan_current_assessment; SELECT ` + columns + ` FROM db1.scan_latest_attempt"`
	before := coordinatorRows(t, f.h, f.scripts, f.sess.ID, read)
	if len(before) != 4 || !strings.HasPrefix(before[0], pass+"|settled|1|") || !strings.Contains(before[0], betaID) || slices.ContainsFunc(before, func(row string) bool { return row != before[0] }) {
		t.Fatalf("complete pass = %q, want one row of %s from every read", before, pass)
	}

	f.scripts.Push("implementer", writes("main.go", "package main\n\nfunc main() {}\n"), delivers("complete", "Wrote main"))
	f.start("writer", "implementer", "Write main", "main.go")
	f.drain()
	f.run("promote_overlay", map[string]any{"overlay_id": f.result("writer", 1).ResultID})
	f.wantPrimary("main.go", "package main\n\nfunc main() {}\n")
	if got := coordinatorRows(t, f.h, f.scripts, f.sess.ID, read); !slices.Equal(got, before) {
		t.Errorf("passes with the change's scan pending = %q, want %q", got, before)
	}

	landed := f.h.SettleNextScan(t, "", wiring.FoundIn)
	canonical, err := scan.CanonicalPath(filepath.Clean(f.dir))
	testutil.FailErr(t, "canonical folder", err)
	if landed.Trigger != api.ScanTriggerLandedChange || landed.CanonicalPath != canonical {
		t.Fatalf("scan after landing = %s of %s, want the landed change in %s", landed.Trigger, landed.CanonicalPath, canonical)
	}
	if got := coordinatorRows(t, f.h, f.scripts, f.sess.ID, read); !slices.Equal(got, before) {
		t.Errorf("passes after the change's scan = %q, want %q", got, before)
	}
	outside := `sqlite3 -readonly "$db/alpha.db" "ATTACH '$db/beta.db' AS db1; ` +
		`SELECT scan_id FROM scan_runs WHERE pass_id IS NULL; SELECT scan_id FROM db1.scan_runs WHERE pass_id IS NULL"`
	if got := coordinatorRows(t, f.h, f.scripts, f.sess.ID, outside); !slices.Equal(got, []string{landed.ID}) {
		t.Errorf("scans outside every pass = %q, want %s in the changed folder alone", got, landed.ID)
	}
}
