package episode

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

type parityFixture struct {
	capture, ledger, rootID, deliveryDir, exactSnapID string
}

func seedParityCapture(t *testing.T) parityFixture {
	t.Helper()
	capture := t.TempDir()
	configDir := filepath.Join(capture, "config")
	testutil.FailErr(t, "mkdir config", os.MkdirAll(configDir, 0o700))
	ledger := filepath.Join(configDir, "store.db")
	database := testdbfixture.OpenPath(t, ledger)

	rootID := "00000000-0000-4000-8000-000000000001"
	childID := "00000000-0000-4000-8000-000000000002"
	projectID := testdbseed.DefaultProjectID
	testdbseed.InsertSession(t, database, rootID, projectID)
	testdbseed.InsertChildSession(t, database, childID, rootID)

	history := store.NewSQL(database)
	history.SetDataDir(configDir)
	turn, err := history.Turns.BeginTurn(t.Context(), store.TurnStart{
		SessionID: rootID, ProjectID: projectID, Origin: store.TurnOriginUser, InputJSON: "{}",
		SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, history.DB(), rootID, string(store.TurnOriginUser))},
	})
	testutil.FailErr(t, "begin turn", err)
	_, err = history.Turns.SettleModelOutput(t.Context(), store.ModelOutput{
		ID: "out-1", TurnAttemptID: turn.Attempt.ID, SessionID: rootID, MessageID: "m2",
		Iteration: 1, ProviderID: "provider", Model: "model", Content: "Done.",
	})
	testutil.FailErr(t, "settle output", err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO session_model_limits (session_id, response_limit) VALUES (?, ?)`, rootID, 2)
	testutil.FailErr(t, "seed allowance", err)
	closeoutJSON, err := json.Marshal(store.TurnCloseout{OutputID: "out-1", Content: "Done.", Visible: true, ModelAuthored: true})
	testutil.FailErr(t, "marshal closeout", err)
	_, err = database.ExecContext(t.Context(), `UPDATE turns SET status='complete' WHERE id=?`, turn.Turn.ID)
	testutil.FailErr(t, "complete turn", err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO turn_attempt_closeouts (turn_attempt_id, closeout_json) VALUES (?, ?)`, turn.Attempt.ID, string(closeoutJSON))
	testutil.FailErr(t, "seed closeout", err)
	_, err = database.ExecContext(t.Context(), `INSERT OR REPLACE INTO session_turn_heads (session_id, turn_id, closeout_attempt_id) VALUES (?, ?, ?)`, rootID, turn.Turn.ID, turn.Attempt.ID)
	testutil.FailErr(t, "seed turn head", err)
	testutil.FailErr(t, "append messages", history.Transcript.AppendMessages(t.Context(), rootID,
		api.Message{ID: "m1", Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel, Content: "Checking.", ToolCalls: []api.ToolCall{{ID: "c1", Name: "read", Args: map[string]any{"path": "app.py"}}}},
		api.Message{ID: "m2", Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel, Content: "Done."},
	))
	readContract, _ := toolcontract.Lookup("read")
	recorder := invocation.NewSQLRecorder(database)
	receipt, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID: projectID, SessionID: rootID, ToolCallID: "c1", ToolName: "read",
		Args: map[string]any{"path": "app.py"}, Contract: readContract,
	})
	testutil.FailErr(t, "begin receipt", err)
	_, err = recorder.Settle(t.Context(), receipt.ID, invocation.Settlement{
		Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: "result",
	})
	testutil.FailErr(t, "settle receipt", err)
	tasks := worker.NewSQLStoreIn(database, configDir)
	testutil.FailErr(t, "insert worker", tasks.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-1", ProjectID: projectID, ParentSessionID: rootID, ChildSessionID: childID,
		AgentType: "implementer", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusMerged,
		SourceCall: api.WorkerSourceCall{ID: "c1"}, Prompt: "Fix app", Brief: "Fix app", ExecutionTarget: api.ExecutionTargetLocal,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"app.py"}},
	}))

	srcRoot, deliveryDir := t.TempDir(), t.TempDir()
	for _, root := range []string{srcRoot, deliveryDir} {
		testutil.FailErr(t, "write app.py", os.WriteFile(filepath.Join(root, "app.py"), []byte("print('ok')\n"), 0o600))
		testutil.FailErr(t, "mkdir vendor", os.MkdirAll(filepath.Join(root, "vendor"), 0o700))
		testutil.FailErr(t, "write vendor", os.WriteFile(filepath.Join(root, "vendor", "dep.py"), []byte("pass\n"), 0o600))
		testutil.FailErr(t, "mkdir overlay", os.MkdirAll(filepath.Join(root, ".paintedwolf"), 0o700))
		testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(root, ".paintedwolf", "local.yaml"), []byte("ok: true\n"), 0o600))
	}
	snapshots := sourcesnapshot.New(database, sourceblob.New(filepath.Join(configDir, "content")), filepath.Join(configDir, "observations.db"),
		backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{backgroundwork.ResourceIO: {Total: 1}}))
	t.Cleanup(func() { testutil.FailErr(t, "close snapshots", snapshots.Close()) })
	exactSnap, err := snapshots.Ensure(t.Context(), sourcesnapshot.Request{Roots: []sourcesnapshot.Root{{Path: srcRoot}}})
	testutil.FailErr(t, "capture exact snapshot", err)

	exactRoots, err := db.New(database).ListSourceSnapshotRoots(t.Context(), exactSnap.ID)
	testutil.FailErr(t, "list exact roots", err)
	for _, reason := range api.AllSourceWindowBoundaryReasonValues() {
		snapID := "snap-" + string(reason)
		_, err := database.ExecContext(t.Context(),
			`INSERT INTO source_snapshots (id, roots_key, merkle_sha256, file_count, total_bytes, capture_quality, created_ts)
			 SELECT ?, roots_key, merkle_sha256, file_count, total_bytes, capture_quality, created_ts FROM source_snapshots WHERE id=?`,
			snapID, exactSnap.ID)
		testutil.FailErr(t, "clone snapshot "+snapID, err)
		_, err = database.ExecContext(t.Context(),
			`INSERT INTO source_snapshot_roots (snapshot_id, root_path, ordinal, manifest_id) VALUES (?, ?, 0, ?)`,
			snapID, exactRoots[0].RootPath, exactRoots[0].ManifestID)
		testutil.FailErr(t, "clone root "+snapID, err)
		_, err = database.ExecContext(t.Context(),
			`INSERT INTO source_snapshot_boundaries (snapshot_id, root_path, path, reason, detail, entries) VALUES (?, ?, 'sub', ?, '', 0)`,
			snapID, exactRoots[0].RootPath, string(reason))
		testutil.FailErr(t, "insert boundary "+snapID, err)
	}

	verifyStore := inspector.NewJSONLStore("evidence")
	testutil.FailErr(t, "append verification", verifyStore.Append(t.Context(), filepath.Join(configDir, project.HostProjectsDirName, projectID), evidence.Record{
		RecordID: "ev-1", GateType: string(evidence.GateTypeVerify), Slot: "tests", RunID: rootID, GateVerdict: "passed",
	}))
	_, err = database.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
	testutil.FailErr(t, "checkpoint closed ledger", err)
	return parityFixture{capture: capture, ledger: ledger, rootID: rootID, deliveryDir: deliveryDir, exactSnapID: exactSnap.ID}
}

func assertEvidenceParity(t *testing.T, f parityFixture, goFacts, pyFacts Evidence) {
	t.Helper()
	if pyFacts.Version != goFacts.Version || pyFacts.RootSessionID != goFacts.RootSessionID || pyFacts.ProjectID != goFacts.ProjectID {
		t.Fatalf("identity mismatch: py=%+v go=%+v", pyFacts, goFacts)
	}
	if !slices.Equal(pyFacts.DeliveredPaths, goFacts.DeliveredPaths) || !slices.Equal(pyFacts.DeliveredPaths, []string{"app.py"}) {
		t.Fatalf("delivered_paths mismatch: py=%v go=%v", pyFacts.DeliveredPaths, goFacts.DeliveredPaths)
	}
	if pyFacts.Execution == nil || goFacts.Execution == nil || pyFacts.Execution.TurnID != goFacts.Execution.TurnID ||
		pyFacts.Execution.Status != goFacts.Execution.Status || pyFacts.Execution.OutputID != goFacts.Execution.OutputID ||
		pyFacts.Execution.Closeout == nil || pyFacts.Execution.Closeout.Content != goFacts.Execution.Closeout.Content {
		t.Fatalf("execution mismatch: py=%+v go=%+v", pyFacts.Execution, goFacts.Execution)
	}
	if pyFacts.Allowance == nil || goFacts.Allowance == nil || *pyFacts.Allowance != *goFacts.Allowance {
		t.Fatalf("allowance mismatch: py=%+v go=%+v", pyFacts.Allowance, goFacts.Allowance)
	}
	if len(pyFacts.Sessions) != len(goFacts.Sessions) || len(pyFacts.Sessions) != 2 ||
		len(pyFacts.Workers) != len(goFacts.Workers) || len(pyFacts.Workers) != 1 ||
		len(pyFacts.Verification) != len(goFacts.Verification) || len(pyFacts.Verification) != 1 {
		t.Fatalf("collection counts mismatch: py=(%d,%d,%d) go=(%d,%d,%d), want (2,1,1)",
			len(pyFacts.Sessions), len(pyFacts.Workers), len(pyFacts.Verification),
			len(goFacts.Sessions), len(goFacts.Workers), len(goFacts.Verification))
	}
	if pyFacts.Verification[0].RecordID != "ev-1" || pyFacts.Verification[0].GateVerdict != "passed" {
		t.Fatalf("verification record incomplete: %+v", pyFacts.Verification[0])
	}
	if pyFacts.Workers[0].ID != goFacts.Workers[0].ID || pyFacts.Workers[0].MergeStatus != goFacts.Workers[0].MergeStatus {
		t.Fatalf("worker mismatch: py=%+v go=%+v", pyFacts.Workers[0], goFacts.Workers[0])
	}
	var pyRoot, goRoot Session
	for _, s := range pyFacts.Sessions {
		if s.ID == f.rootID {
			pyRoot = s
		}
	}
	for _, s := range goFacts.Sessions {
		if s.ID == f.rootID {
			goRoot = s
		}
	}
	if len(pyRoot.Messages) != len(goRoot.Messages) || len(pyRoot.Messages) != 2 || len(pyRoot.Messages[0].ToolCalls) != 1 ||
		len(pyRoot.Invocations) != len(goRoot.Invocations) || len(pyRoot.Invocations) != 1 ||
		pyRoot.Invocations[0].ToolCallID != "c1" || pyRoot.Invocations[0].Tool != "read" {
		t.Fatalf("root session mismatch: py=%+v go=%+v", pyRoot, goRoot)
	}
	if !pyFacts.Snapshots[f.exactSnapID].MatchesDelivered || !goFacts.Snapshots[f.exactSnapID].MatchesDelivered {
		t.Fatalf("exact snapshot mismatch: py=%+v go=%+v", pyFacts.Snapshots[f.exactSnapID], goFacts.Snapshots[f.exactSnapID])
	}
	for _, reason := range api.AllSourceWindowBoundaryReasonValues() {
		snapID := "snap-" + string(reason)
		wantMatch := !reason.IsBudgeted()
		if pyFacts.Snapshots[snapID].MatchesDelivered != goFacts.Snapshots[snapID].MatchesDelivered || pyFacts.Snapshots[snapID].MatchesDelivered != wantMatch {
			t.Fatalf("boundary %q mismatch: py=%v go=%v want=%v", reason, pyFacts.Snapshots[snapID].MatchesDelivered, goFacts.Snapshots[snapID].MatchesDelivered, wantMatch)
		}
	}
}

func TestPythonLedgerReaderMatchesApplicationReaderAndTrainingBundle(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	testutil.FailErr(t, "resolve repo root", err)
	f := seedParityCapture(t)

	goFacts, err := Read(t.Context(), f.ledger, f.rootID)
	testutil.FailErr(t, "application Read", err)
	testutil.FailErr(t, "application ReadSources", goFacts.ReadSources(t.Context(), f.ledger, f.deliveryDir))

	manifest, err := WriteBundle(t.Context(), BundleRequest{
		Ledger: f.ledger, Captures: filepath.Join(t.TempDir(), "none"), Project: f.deliveryDir, SessionID: f.rootID, Out: filepath.Join(t.TempDir(), "bundle"),
	})
	testutil.FailErr(t, "WriteBundle", err)
	if manifest.Schema != BundleSchema || manifest.RootSessionID != f.rootID {
		t.Fatalf("training bundle manifest = %+v", manifest)
	}

	script := `
import json, pathlib, sys
sys.path.insert(0, str(pathlib.Path(sys.argv[1]) / 'scripts' / 'coordinator-benchmark'))
import episode_evidence
facts = episode_evidence.export(pathlib.Path(sys.argv[2]), {'session_id': sys.argv[3], 'project_dir': sys.argv[4]}, pathlib.Path(sys.argv[1]))
print(json.dumps(facts))
`
	out, err := exec.CommandContext(t.Context(), "python3", "-c", script, repoRoot, f.capture, f.rootID, f.deliveryDir).CombinedOutput()
	if err != nil {
		t.Fatalf("python direct ledger reader failed: %v\n%s", err, string(out))
	}
	var pyFacts Evidence
	testutil.FailErr(t, "decode python evidence", json.Unmarshal(out, &pyFacts))
	assertEvidenceParity(t, f, goFacts, pyFacts)
}
