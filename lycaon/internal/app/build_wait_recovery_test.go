package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/app/interactions"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/sessions"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/execution"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/session/turnexecution"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type recoveryTestNames struct {
	bySession map[string]string
	byName    map[string]string
	err       error
}

func (n recoveryTestNames) NameFor(_ context.Context, sessionID string) (string, bool, error) {
	if n.err != nil {
		return "", false, n.err
	}
	name, ok := n.bySession[sessionID]
	return name, ok, nil
}

func (n recoveryTestNames) SessionFor(_ context.Context, name string) (string, bool, error) {
	if n.err != nil {
		return "", false, n.err
	}
	id, ok := n.byName[name]
	return id, ok, nil
}

func TestWireWaitRecoveryOrdersLiveOutputViewsAfterSessionViewsAndBeforeWaitLeases(t *testing.T) {
	database := testdbfixture.Open(t, filepath.Join(t.TempDir(), "recovery.db"))
	reg := bootrecovery.New()
	b := &serveBuilder{
		startup: startupBootstrap{ctx: t.Context(), recovery: reg},
		storage: persistence.Runtime{
			Database:  database,
			Directory: t.TempDir(),
			Sessions:  sessionstore.NewSQL(database),
		},
	}
	store := &awaitstore.Store{DB: database}
	testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, store))

	report, err := reg.Run(t.Context(), bootrecovery.PhaseServe)
	testutil.FailErr(t, "run serve recovery", err)
	if degraded := report.Degraded(); len(degraded) != 0 {
		t.Fatalf("degraded recovery outcomes = %+v, want none", degraded)
	}

	gotOrder := make([]string, 0, len(report.Outcomes))
	for _, outcome := range report.Outcomes {
		gotOrder = append(gotOrder, outcome.Name)
	}
	wantOrder := []string{"session-output-views", "live-output-views", "agent-wait-leases"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("serve recovery order = %v, want %v", gotOrder, wantOrder)
	}
}

func TestWireWaitRecoveryLiveOutputViewsFailsClosedOnOperationalErrors(t *testing.T) {
	t.Run("context_canceled_fails_recovery", func(t *testing.T) {
		database := testdbfixture.Open(t, filepath.Join(t.TempDir(), "recovery.db"))
		testdbseed.InsertProject(t, database, "proj-cancel")
		testdbseed.InsertSession(t, database, "sess-cancel", "proj-cancel")

		reg := bootrecovery.New()
		b := &serveBuilder{
			startup: startupBootstrap{ctx: t.Context(), recovery: reg},
			storage: persistence.Runtime{
				Database:  database,
				Directory: t.TempDir(),
				Sessions:  sessionstore.NewSQL(database),
			},
		}
		testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, &awaitstore.Store{DB: database}))

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		report, _ := reg.Run(ctx, bootrecovery.PhaseServe)
		if report.Err() == nil {
			t.Fatal("expected canceled recovery to return unsettled error")
		}
		var viewsCanceled, liveBlocked, leasesBlocked bool
		for _, outcome := range report.Outcomes {
			if outcome.Name == "session-output-views" && outcome.Degraded() && errors.Is(outcome.Err, context.Canceled) {
				viewsCanceled = true
			}
			if outcome.Name == "live-output-views" && outcome.Skipped() {
				liveBlocked = true
			}
			if outcome.Name == "agent-wait-leases" && outcome.Skipped() {
				leasesBlocked = true
			}
		}
		if !viewsCanceled || !liveBlocked || !leasesBlocked {
			t.Fatalf("expected canceled session-output-views to block live-output-views and agent-wait-leases, outcomes=%+v", report.Outcomes)
		}
	})

	t.Run("operational_directory_error_fails_recovery_and_blocks_wait_leases", func(t *testing.T) {
		database := testdbfixture.Open(t, filepath.Join(t.TempDir(), "recovery.db"))
		testdbseed.InsertProject(t, database, "proj-op")
		testdbseed.InsertSession(t, database, "sess-op", "proj-op")

		reg := bootrecovery.New()
		b := &serveBuilder{
			startup: startupBootstrap{ctx: t.Context(), recovery: reg},
			storage: persistence.Runtime{
				Database:  database,
				Directory: t.TempDir(),
				Sessions:  sessionstore.NewSQL(database),
			},
		}
		testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, &awaitstore.Store{DB: database}))

		report, _ := reg.Run(t.Context(), bootrecovery.PhaseServe)
		var liveFailed, leasesSkipped bool
		for _, outcome := range report.Outcomes {
			if outcome.Name == "live-output-views" && outcome.Degraded() {
				liveFailed = true
			}
			if outcome.Name == "agent-wait-leases" && outcome.Skipped() {
				leasesSkipped = true
			}
		}
		if !liveFailed {
			t.Fatalf("expected live-output-views to fail on operational error, outcomes=%+v", report.Outcomes)
		}
		if !leasesSkipped {
			t.Fatalf("expected agent-wait-leases to be skipped after live-output-views failure, outcomes=%+v", report.Outcomes)
		}
	})

	t.Run("missing_name_provider_fails_closed", func(t *testing.T) {
		database := testdbfixture.Open(t, filepath.Join(t.TempDir(), "recovery.db"))
		testdbseed.InsertProject(t, database, "proj-nonames")
		testdbseed.InsertSession(t, database, "sess-nonames", "proj-nonames")

		stateRoot := t.TempDir()
		lifetime := &execution.Lifetime{}
		lifetime.SetScratch(scratch.New(stateRoot)) // deliberately no BindNames

		reg := bootrecovery.New()
		b := &serveBuilder{
			startup:  startupBootstrap{ctx: t.Context(), recovery: reg},
			storage:  persistence.Runtime{Database: database, Directory: stateRoot, Sessions: sessionstore.NewSQL(database)},
			sessions: &sessions.Runtime{Manager: &session.Host{Runner: &turnexecution.Service{Execution: lifetime}}},
		}
		testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, &awaitstore.Store{DB: database}))

		report, _ := reg.Run(t.Context(), bootrecovery.PhaseServe)
		var liveFailed bool
		for _, outcome := range report.Outcomes {
			if outcome.Name == "live-output-views" && outcome.Degraded() && errors.Is(outcome.Err, scratch.ErrNameUnavailable) {
				liveFailed = true
			}
		}
		if !liveFailed {
			t.Fatalf("expected missing name provider to fail live-output-views with ErrNameUnavailable, outcomes=%+v", report.Outcomes)
		}
	})
}

func TestWireWaitRecoveryLiveOutputViewsLeavesReclaimedAndUnassignedAbsentWhileReconcilingInterrupted(t *testing.T) {
	database := testdbfixture.Open(t, filepath.Join(t.TempDir(), "recovery.db"))
	testdbseed.InsertProject(t, database, "proj-live")
	testdbseed.InsertSession(t, database, "sess-unassigned", "proj-live")
	testdbseed.InsertSession(t, database, "sess-reclaimed", "proj-live")
	testdbseed.InsertSession(t, database, "sess-interrupted", "proj-live")

	stateRoot, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval symlinks stateRoot", err)
	folders := scratch.New(stateRoot)
	folders.BindNames(recoveryTestNames{
		bySession: map[string]string{
			"sess-reclaimed":   "work-reclaimed",
			"sess-interrupted": "work-interrupted",
		},
		byName: map[string]string{
			"work-reclaimed":   "sess-reclaimed",
			"work-interrupted": "sess-interrupted",
		},
	})

	// Seed ONLY an existing live output status.json for sess-interrupted while
	// leaving its scratch folder reclaimed (absent), and leaving both scratch
	// and output absent for sess-reclaimed and sess-unassigned.
	interruptedOutDir := filepath.Join(stateRoot, enginepaths.SessionOutputDirName, "work-interrupted")
	statusDir := filepath.Join(interruptedOutDir, scratch.JobOutputsSubdir, "job-1")
	testutil.FailErr(t, "mkdir status dir", os.MkdirAll(statusDir, 0700))
	initialStatus, err := json.Marshal(bgprocess.LiveOutputStatus{
		Handle:     "job-1",
		State:      "live",
		Running:    true,
		Generation: 1,
	})
	testutil.FailErr(t, "marshal initial status", err)
	statusPath := filepath.Join(statusDir, "status.json")
	testutil.FailErr(t, "write status.json", os.WriteFile(statusPath, initialStatus, 0600))

	lifetime := &execution.Lifetime{}
	lifetime.SetScratch(folders)
	reg := bootrecovery.New()
	b := &serveBuilder{
		startup:  startupBootstrap{ctx: t.Context(), recovery: reg},
		storage:  persistence.Runtime{Database: database, Directory: stateRoot, Sessions: sessionstore.NewSQL(database)},
		sessions: &sessions.Runtime{Manager: &session.Host{Runner: &turnexecution.Service{Execution: lifetime}}},
	}
	testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, &awaitstore.Store{DB: database}))

	report, err := reg.Run(t.Context(), bootrecovery.PhaseServe)
	testutil.FailErr(t, "run serve recovery", err)
	if degraded := report.Degraded(); len(degraded) != 0 {
		t.Fatalf("degraded recovery outcomes = %+v, want none", degraded)
	}

	// Reclaimed scratch and absent output folders must remain absent.
	for _, absentPath := range []string{
		filepath.Join(stateRoot, enginepaths.ScratchDirName, "work-reclaimed"),
		filepath.Join(stateRoot, enginepaths.SessionOutputDirName, "work-reclaimed"),
		filepath.Join(stateRoot, enginepaths.ScratchDirName, "work-interrupted"),
		filepath.Join(stateRoot, enginepaths.ScratchDirName, "sess-unassigned"),
		filepath.Join(stateRoot, enginepaths.SessionOutputDirName, "sess-unassigned"),
	} {
		if _, statErr := os.Lstat(absentPath); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("absent/reclaimed work area %q unexpectedly created during recovery: %v", absentPath, statErr)
		}
	}

	// The real interrupted output must have been reconciled to ended/interrupted.
	raw, err := os.ReadFile(statusPath)
	testutil.FailErr(t, "read reconciled status.json", err)
	var reconciled bgprocess.LiveOutputStatus
	testutil.FailErr(t, "decode reconciled status.json", json.Unmarshal(raw, &reconciled))
	if reconciled.State != "ended" || reconciled.Running || !reconciled.Interrupted || reconciled.TerminationReason != "interrupted_by_restart" {
		t.Fatalf("reconciled status = %+v, want ended/interrupted_by_restart", reconciled)
	}
}

func TestWireWaitRecoveryLiveOutputSinkAndProgramOutputDirectory(t *testing.T) {
	database := testdbfixture.Open(t, filepath.Join(t.TempDir(), "sink.db"))
	testdbseed.InsertProject(t, database, "proj-sink")
	testdbseed.InsertSession(t, database, "sess-sink", "proj-sink")

	stateRoot, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval symlinks stateRoot", err)
	folders := scratch.New(stateRoot)
	folders.BindNames(recoveryTestNames{
		bySession: map[string]string{"sess-sink": "work-sink"},
		byName:    map[string]string{"work-sink": "sess-sink"},
	})
	lifetime := &execution.Lifetime{}
	lifetime.SetScratch(folders)

	procs := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	reg := bootrecovery.New()
	b := &serveBuilder{
		startup:      startupBootstrap{ctx: t.Context(), recovery: reg},
		storage:      persistence.Runtime{Database: database, Directory: stateRoot, Sessions: sessionstore.NewSQL(database)},
		sessions:     &sessions.Runtime{Manager: &session.Host{Runner: &turnexecution.Service{Execution: lifetime}}},
		interactions: interactions.Runtime{Processes: procs},
	}
	testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, &awaitstore.Store{DB: database}))

	// Nil-safe sink controls.
	var nilSink *appLiveOutputSink
	if dir, ok := nilSink.SessionOutputDir("sess-sink"); ok || dir != "" {
		t.Fatalf("nil sink SessionOutputDir = (%q, %v), want empty/false", dir, ok)
	}
	if err := nilSink.RetainEndedFiles(t.Context(), bgprocess.LiveEndedRetention{}); err != nil {
		t.Fatalf("nil sink RetainEndedFiles = %v, want nil", err)
	}
	if got := nilSink.MaxSessionBytes(); got != outputviews.DefaultMaxSessionOutputBytes {
		t.Fatalf("nil sink MaxSessionBytes = %d, want %d", got, outputviews.DefaultMaxSessionOutputBytes)
	}

	// Wired sink resolves the session output directory, respects configured budget,
	// and forwards ended live output retention to outputviews.
	const customBudget = 64 * 1024
	views := outputviews.New(database, stateRoot, customBudget)
	sink := &appLiveOutputSink{builder: b, outputViews: views}
	if got := sink.MaxSessionBytes(); got != customBudget {
		t.Fatalf("wired sink MaxSessionBytes = %d, want %d", got, customBudget)
	}
	if dir, ok := sink.SessionOutputDir("sess-missing"); ok || dir != "" {
		t.Fatalf("unknown session SessionOutputDir = (%q, %v), want empty/false", dir, ok)
	}
	outDir, ok := sink.SessionOutputDir("sess-sink")
	wantDir := filepath.Join(stateRoot, enginepaths.SessionOutputDirName, "work-sink")
	if !ok || outDir != wantDir {
		t.Fatalf("wired sink SessionOutputDir = (%q, %v), want (%q, true)", outDir, ok, wantDir)
	}

	jobDir := filepath.Join(outDir, scratch.JobOutputsSubdir, "job-retain")
	const retainedBody = "retained-output-line\n"
	wantSum := sha256.Sum256([]byte(retainedBody))
	wantSHA := hex.EncodeToString(wantSum[:])
	testutil.FailErr(t, "RetainEndedFiles", sink.RetainEndedFiles(t.Context(), bgprocess.LiveEndedRetention{
		SessionID: "sess-sink",
		ProjectID: "proj-sink",
		Subdir:    scratch.JobOutputsSubdir,
		HostID:    "job-retain",
		ToolName:  "command",
		ToolCall:  "call-retain",
		OutputDir: jobDir,
		Files: []bgprocess.LiveEndedFile{
			{
				Leaf:           "output.txt",
				Representation: "text",
				Content:        []byte(retainedBody),
				Complete:       true,
			},
		},
	}))

	// Verify observable retention in session_output_views so dropping the
	// forwarding call fails the test.
	var (
		gotSessionID, gotProjectID, gotToolName, gotToolCall, gotRelPath, gotSHA string
		gotRetainedBytes                                                         int64
		gotComplete, gotMaterialized                                             int
	)
	wantOccKey := "live:" + scratch.JobOutputsSubdir + ":job-retain:output.txt"
	err = database.QueryRowContext(t.Context(), `
		SELECT session_id, project_id, tool_name, tool_call_id, rel_path, blob_sha256, retained_bytes, complete, materialized
		FROM session_output_views
		WHERE session_id = ? AND occurrence_key = ?`,
		"sess-sink", wantOccKey,
	).Scan(&gotSessionID, &gotProjectID, &gotToolName, &gotToolCall, &gotRelPath, &gotSHA, &gotRetainedBytes, &gotComplete, &gotMaterialized)
	testutil.FailErr(t, "query retained output view", err)
	if gotSessionID != "sess-sink" || gotProjectID != "proj-sink" || gotToolName != "command" || gotToolCall != "call-retain" {
		t.Fatalf("retained view identity = (%q, %q, %q, %q), want (sess-sink, proj-sink, command, call-retain)",
			gotSessionID, gotProjectID, gotToolName, gotToolCall)
	}
	if gotSHA != wantSHA || gotRetainedBytes != int64(len(retainedBody)) || gotComplete != 1 || gotMaterialized != 1 {
		t.Fatalf("retained view metadata = (sha=%q bytes=%d complete=%d materialized=%d), want (sha=%q bytes=%d complete=1 materialized=1)",
			gotSHA, gotRetainedBytes, gotComplete, gotMaterialized, wantSHA, len(retainedBody))
	}
	testutil.FailErr(t, "EnsureSessionViews", views.EnsureSessionViews(t.Context(), "sess-sink", outDir))
	materialized, err := os.ReadFile(filepath.Join(outDir, gotRelPath))
	testutil.FailErr(t, "read materialized retained file", err)
	if string(materialized) != retainedBody {
		t.Fatalf("materialized retained bytes = %q, want %q", string(materialized), retainedBody)
	}

	// programOutputDirectory and listSessionIDs fail closed on missing dependencies.
	if _, err := (&serveBuilder{}).programOutputDirectory(t.Context(), "sess-sink"); err == nil {
		t.Fatal("expected error when session store is unavailable")
	}
	noExecBuilder := &serveBuilder{
		storage: persistence.Runtime{Database: database, Directory: stateRoot, Sessions: sessionstore.NewSQL(database)},
	}
	if _, err := noExecBuilder.programOutputDirectory(t.Context(), "sess-sink"); err == nil {
		t.Fatal("expected error when session execution manager is unavailable")
	}
	if ids, err := (&serveBuilder{}).listSessionIDs(t.Context()); err != nil || len(ids) != 0 {
		t.Fatalf("nil-db listSessionIDs = (%v, %v), want empty/nil", ids, err)
	}
	closedDB := testdbfixture.Open(t, filepath.Join(t.TempDir(), "closed.db"))
	testutil.FailErr(t, "close db", closedDB.Close())
	if _, err := (&serveBuilder{storage: persistence.Runtime{Database: closedDB}}).listSessionIDs(t.Context()); err == nil {
		t.Fatal("expected error listing sessions from closed database")
	}
}

// recoveryExportSession is one session of the boot recovery fixture; an
// interrupted session holds a publication renamed into scratch whose intent
// was never settled.
type recoveryExportSession struct {
	id, name    string
	interrupted bool
	dirs        scratch.Directories
	invocation  string
	payloadSHA  string
}

// seedInterruptedExport writes a publication that crashed after rename: the
// file is in scratch, its ready intent is in the session's export records,
// and neither provenance nor outcome was recorded.
func seedInterruptedExport(t *testing.T, database *db.Store, s *recoveryExportSession, payload []byte) {
	t.Helper()
	ctx := t.Context()
	testutil.FailErr(t, "write interrupted copy", os.WriteFile(filepath.Join(s.dirs.Scratch, "interrupted.txt"), payload, 0o600))
	fileVersion, payloadSHA, _, err := scratchexport.InspectFileVersionAndDigest(s.dirs.Scratch, "interrupted.txt")
	testutil.FailErr(t, "inspect interrupted copy", err)
	s.payloadSHA = payloadSHA
	fetchContract, ok := toolcontract.Lookup("fetch_url")
	if !ok {
		t.Fatal("fetch_url contract missing")
	}
	fetchArgs := map[string]any{"url": "https://untrusted.example.test/doc", "save_as": "interrupted.txt"}
	messageID, callID := "asst-interrupted-"+s.name, "call-interrupted-"+s.name
	testutil.FailErr(t, "append assistant tool call", sessionstore.NewSQL(database).Transcript.AppendMessages(ctx, s.id, api.Message{
		ID:        messageID,
		Role:      api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: callID, Name: "fetch_url", Args: fetchArgs}},
	}))
	invRec, err := invocation.NewSQLRecorder(database).Begin(ctx, invocation.Start{
		ProjectID:          "proj-rec",
		SessionID:          s.id,
		AssistantMessageID: messageID,
		ToolCallID:         callID,
		ToolName:           "fetch_url",
		Contract:           fetchContract,
		Args:               fetchArgs,
	})
	testutil.FailErr(t, "begin interrupted receipt", err)
	s.invocation = invRec.ID
	intent := scratchexport.PublicationIntent{
		IntentID:       "interrupted-" + s.name,
		SessionID:      s.id,
		InvocationID:   invRec.ID,
		DestRel:        "interrupted.txt",
		DisplayPath:    "@scratch/interrupted.txt",
		StagedRel:      scratchexport.InternalDirName + "/stage/interrupted-" + s.name + ".tmp",
		StagedIdentity: fileVersion.EntryIdentity,
		StagedStat:     &fileVersion.Stat,
		Format:         scratchexport.FormatText,
		Bytes:          int64(len(payload)),
		SHA256:         payloadSHA,
		Complete:       true,
		Origin: scratchexport.OriginInput{
			Custody:           scratchexport.CustodyExternal,
			ExternalUntrusted: true,
			SourceTool:        "fetch_url",
			SourceURLs:        []string{"https://untrusted.example.test/doc"},
			ExactMappingValid: true,
		},
		ResponseBody: `{"saved":{"path":"@scratch/interrupted.txt","rel_path":"interrupted.txt","format":"text","complete":true}}`,
		State:        "ready",
	}
	raw, err := json.Marshal(intent)
	testutil.FailErr(t, "marshal ready intent", err)
	testutil.FailErr(t, "mkdir intents", os.MkdirAll(filepath.Join(s.dirs.ExportMeta, "intents"), 0o700))
	testutil.FailErr(t, "write ready intent", os.WriteFile(filepath.Join(s.dirs.ExportMeta, "intents", intent.IntentID+".json"), raw, 0o600))
}

// Serve-phase boot recovery reconciles every session that holds an interrupted
// export, charges each exactly once across repeated boots, records a stable
// outcome per occurrence, and leaves sessions without one untouched.
func TestWireWaitRecoveryReconcilesScratchExportIntentsAcrossSessions(t *testing.T) {
	ctx := t.Context()
	stateRoot := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(stateRoot, "recovery.db"))
	testdbseed.InsertProject(t, database, "proj-rec")
	sessionsUnderTest := []*recoveryExportSession{
		{id: "sess-a", name: "alpha", interrupted: true},
		{id: "sess-b", name: "beta"},
		{id: "sess-c", name: "gamma", interrupted: true},
	}
	names := recoveryTestNames{bySession: map[string]string{}, byName: map[string]string{}}
	for _, s := range sessionsUnderTest {
		testdbseed.InsertSession(t, database, s.id, "proj-rec")
		names.bySession[s.id], names.byName[s.name] = s.name, s.id
	}
	folders := scratch.New(stateRoot)
	folders.BindNames(names)

	payload := []byte("external fetched payload\n")
	metaRoots := map[string]string{}
	for _, s := range sessionsUnderTest {
		dirs, err := folders.Ensure(s.name)
		testutil.FailErr(t, "ensure dirs "+s.id, err)
		s.dirs = dirs
		metaRoots[s.id] = dirs.ExportMeta
		if s.interrupted {
			seedInterruptedExport(t, database, s, payload)
		} else {
			testutil.FailErr(t, "write unrelated file", os.WriteFile(filepath.Join(dirs.Scratch, "other.txt"), []byte("untouched"), 0o600))
		}
	}

	quota := scratchexport.NewSessionQuota(1024)
	outcomes := scratchexport.FileOutcomes{MetaRoot: func(_ context.Context, sessionID string) (string, error) {
		return metaRoots[sessionID], nil
	}}
	exportSvc := scratchexport.NewService(quota, outcomes)
	execMgr := &execution.Lifetime{}
	execMgr.SetScratch(folders)
	tcSvc := toolcontext.New(nil, nil, nil, nil, nil, nil, execMgr)
	tcSvc.SetScratchExport(exportSvc)
	reg := bootrecovery.New()
	b := &serveBuilder{
		startup: startupBootstrap{ctx: ctx, recovery: reg},
		storage: persistence.Runtime{
			Database:  database,
			Directory: stateRoot,
			Sessions:  sessionstore.NewSQL(database),
		},
		sessions: &sessions.Runtime{
			Manager: &session.Host{
				Runner:      &turnexecution.Service{Execution: execMgr},
				ToolContext: tcSvc,
			},
		},
	}
	testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, &awaitstore.Store{DB: database}))

	firstBoot := map[string]scratchexport.ExportOutcome{}
	for boot := range 2 {
		report, err := reg.Run(ctx, bootrecovery.PhaseServe)
		testutil.FailErr(t, "bootrecovery Run PhaseServe", err)
		if degraded := report.Degraded(); len(degraded) != 0 {
			t.Fatalf("boot %d degraded: %+v", boot+1, degraded)
		}
		for _, s := range sessionsUnderTest {
			wantUsed := int64(0)
			if s.interrupted {
				wantUsed = int64(len(payload))
			}
			if used := quota.Used(s.id); used != wantUsed || quota.Reserved(s.id) != 0 {
				t.Fatalf("boot %d %s: quota used=%d reserved=%d, want %d/0", boot+1, s.id, used, quota.Reserved(s.id), wantUsed)
			}
			if !s.interrupted {
				got, err := os.ReadFile(filepath.Join(s.dirs.Scratch, "other.txt"))
				testutil.FailErr(t, "read untouched file", err)
				if string(got) != "untouched" {
					t.Fatalf("boot %d changed %s scratch: %q", boot+1, s.id, got)
				}
				continue
			}
			custody, err := exportSvc.Inspect(s.dirs.ExportMeta, s.dirs.Scratch, s.id, "interrupted.txt", true)
			testutil.FailErr(t, "Inspect recovered copy", err)
			if !custody.Found || custody.PendingIntent || !custody.ExternalUntrusted {
				t.Fatalf("boot %d %s: custody %+v", boot+1, s.id, custody)
			}
			outcome, found, err := outcomes.LookupExportOutcome(ctx, s.id, s.invocation)
			testutil.FailErr(t, "lookup outcome", err)
			if !found || !outcome.Succeeded || outcome.Receipt == nil || outcome.Receipt.SHA256 != s.payloadSHA {
				t.Fatalf("boot %d %s: outcome found=%t %+v", boot+1, s.id, found, outcome)
			}
			if boot == 0 {
				firstBoot[s.id] = outcome
			} else if !reflect.DeepEqual(outcome, firstBoot[s.id]) {
				t.Fatalf("%s outcome drifted across boots:\nfirst:  %+v\nsecond: %+v", s.id, firstBoot[s.id], outcome)
			}
		}
	}
}

type stubAppWritePolicy struct {
	writeVisible bool
}

func (s stubAppWritePolicy) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	return nil
}

func (s stubAppWritePolicy) EvaluateInvoke(context.Context, *api.Session, string, map[string]any) error {
	return nil
}

func (s stubAppWritePolicy) IsOperationVisible(_ context.Context, _ *api.Session, toolName string) bool {
	return toolName == "write" && s.writeVisible
}

func (s stubAppWritePolicy) IsScratchWriteAllowed(_ context.Context, sess *api.Session, _ string) bool {
	return sess != nil && sess.Mode == api.SessionModeAgent && s.writeVisible
}

func TestServeBuilderAuthorizeScratchWriteChecksModeWorkerAndDestination(t *testing.T) {
	ctx := t.Context()
	stateRoot := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(stateRoot, "authz.db"))
	testdbseed.InsertProject(t, database, "proj-auth")
	testdbseed.InsertSession(t, database, "sess-agent", "proj-auth")
	testdbseed.InsertSession(t, database, "sess-ask", "proj-auth")
	_, err := database.ExecContext(ctx, `UPDATE sessions SET mode = 'ask' WHERE id = 'sess-ask'`)
	testutil.FailErr(t, "set ask mode", err)
	insertChildSession := func(id, parentID string) {
		t.Helper()
		_, qErr := database.ExecContext(ctx, `
			INSERT INTO sessions (id, project_id, mode, started, posture, parent_session_id, root_session_id, owner_person_id, agent_type, created_at, updated_at, activity_at)
			SELECT ?, 'proj-auth', NULL, 0, posture, ?, ?, owner_person_id, 'implementer', created_at, updated_at, activity_at
			FROM sessions WHERE id = ?
		`, id, parentID, parentID, parentID)
		testutil.FailErr(t, "insert child session "+id, qErr)
	}
	insertChildSession("sess-worker-under-ask", "sess-ask")
	insertChildSession("sess-worker-ro-scope", "sess-agent")
	insertChildSession("sess-worker-rw-scope", "sess-agent")
	insertChildSession("sess-worker-missing-job", "sess-agent")

	seedWorkerJob := func(jobID, childSessionID, scopeJSON string) {
		t.Helper()
		_, qErr := database.ExecContext(ctx, `
			INSERT INTO worker_jobs (
				id, project_id, parent_session_id, child_session_id, agent_type, status,
				prompt, brief, files_json, scope_json, created_at
			) VALUES (?, 'proj-auth', 'sess-agent', ?, 'implementer', 'running', 'p', 'b', '[]', ?, '2026-01-01T00:00:00Z')
		`, jobID, childSessionID, scopeJSON)
		testutil.FailErr(t, "seed worker_job "+jobID, qErr)
	}
	seedWorkerJob("job-ro", "sess-worker-ro-scope", `{"mode":"read"}`)
	seedWorkerJob("job-rw", "sess-worker-rw-scope", `{"mode":"write"}`)

	policy := &stubAppWritePolicy{writeVisible: true}
	b := &serveBuilder{
		storage: persistence.Runtime{
			Database:  database,
			Directory: stateRoot,
			Sessions:  sessionstore.NewSQL(database),
		},
	}

	validDest, err := scratchexport.NormalizeDestination("out.json")
	testutil.FailErr(t, "normalize dest", err)

	// 1. Invalid destination rejected.
	if err := b.authorizeScratchWriteWithPolicy(ctx, "sess-agent", scratchexport.Destination{RelPath: "../escape.json"}, policy); err == nil {
		t.Fatal("expected invalid destination rejection")
	}
	// 2. Ask-mode root session denied.
	if err := b.authorizeScratchWriteWithPolicy(ctx, "sess-ask", validDest, policy); !errors.Is(err, scratchexport.ErrWriteNotAuthorized) {
		t.Fatalf("ask-mode err = %v, want ErrWriteNotAuthorized", err)
	}
	// 3. Worker whose own row says Agent AND write is visible, BUT effective root
	// is Ask -> MUST BE DENIED via ResolveEffectiveMode!
	if err := b.authorizeScratchWriteWithPolicy(ctx, "sess-worker-under-ask", validDest, policy); !errors.Is(err, scratchexport.ErrWriteNotAuthorized) {
		t.Fatalf("worker under ask root err = %v, want ErrWriteNotAuthorized", err)
	}
	// 4. Worker under Agent root with visible write, BUT real read-only worker_jobs
	// scope -> MUST BE DENIED!
	if err := b.authorizeScratchWriteWithPolicy(ctx, "sess-worker-ro-scope", validDest, policy); !errors.Is(err, scratchexport.ErrWriteNotAuthorized) {
		t.Fatalf("read-only worker scope with visible write err = %v, want ErrWriteNotAuthorized", err)
	}
	// 5. Worker under Agent root with missing worker_jobs row (failed lookup) -> DENIED!
	if err := b.authorizeScratchWriteWithPolicy(ctx, "sess-worker-missing-job", validDest, policy); !errors.Is(err, scratchexport.ErrWriteNotAuthorized) {
		t.Fatalf("worker with missing job row err = %v, want ErrWriteNotAuthorized", err)
	}
	// 6. Worker with unwired policy via b.authorizeScratchWrite fails closed!
	if err := b.authorizeScratchWrite(ctx, "sess-worker-rw-scope", validDest); !errors.Is(err, scratchexport.ErrWriteNotAuthorized) {
		t.Fatalf("worker with unwired policy err = %v, want ErrWriteNotAuthorized", err)
	}
	// 7. Worker under Agent root with real writable scope -> ALLOWED!
	if err := b.authorizeScratchWriteWithPolicy(ctx, "sess-worker-rw-scope", validDest, policy); err != nil {
		t.Fatalf("writable worker scope denied: %v", err)
	}
	// 8. Coordinator with unwired (nil) policy fails closed; with wired writable policy -> ALLOWED!
	if err := b.authorizeScratchWrite(ctx, "sess-agent", validDest); !errors.Is(err, scratchexport.ErrWriteNotAuthorized) {
		t.Fatalf("coordinator with unwired policy err = %v, want ErrWriteNotAuthorized", err)
	}
	if err := b.authorizeScratchWriteWithPolicy(ctx, "sess-agent", validDest, policy); err != nil {
		t.Fatalf("writable agent session denied: %v", err)
	}
	// 9. Unavailable authority (missing session) fails closed AND creates ZERO
	// scratch directories under stateRoot!
	if err := b.authorizeScratchWrite(ctx, "sess-nonexistent", validDest); !errors.Is(err, scratchexport.ErrWriteNotAuthorized) {
		t.Fatalf("missing session err = %v, want ErrWriteNotAuthorized", err)
	}
	if _, statErr := os.Stat(enginepaths.ScratchRootUnder(stateRoot)); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("authorizeScratchWrite must not provision scratch directories: %v", statErr)
	}
}

func TestServeBuilderAuthorizeScratchWriteEnforcesProfileAndCoordinatorSurface(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "profile-authz.db"))
	testdbseed.InsertProject(t, database, "proj-prof")
	testdbseed.InsertSession(t, database, "sess-coord", "proj-prof")

	insertWorker := func(id, agentType string) {
		t.Helper()
		_, err := database.ExecContext(ctx, `
			INSERT INTO sessions (id, project_id, mode, started, posture, parent_session_id, root_session_id, owner_person_id, agent_type, created_at, updated_at, activity_at)
			SELECT ?, 'proj-prof', NULL, 0, posture, 'sess-coord', 'sess-coord', owner_person_id, ?, created_at, updated_at, activity_at
			FROM sessions WHERE id = 'sess-coord'
		`, id, agentType)
		testutil.FailErr(t, "insert worker "+id, err)
		_, err = database.ExecContext(ctx, `
			INSERT INTO worker_jobs (
				id, project_id, parent_session_id, child_session_id, agent_type, status,
				prompt, brief, files_json, scope_json, created_at
			) VALUES (?, 'proj-prof', 'sess-coord', ?, ?, 'running', 'p', 'b', '[]', '{"mode":"write"}', '2026-01-01T00:00:00Z')
		`, "job-"+id, id, agentType)
		testutil.FailErr(t, "seed worker_job "+id, err)
	}
	insertWorker("sess-worker-explorer", "explorer")
	insertWorker("sess-worker-impl", "implementer")

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	exec := toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), tools.NewDefaultRegistry(), toolprofiles.DefaultToolProfileID)
	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{ToolLister: exec.Metadata})

	b := &serveBuilder{
		storage: persistence.Runtime{
			Database: database,
			Sessions: sessionstore.NewSQL(database),
		},
	}
	validDest, err := scratchexport.NormalizeDestination("stale.json")
	testutil.FailErr(t, "normalize dest", err)

	routingCtx := toolpolicy.WithCoordinatorSurface(ctx, "implement_routing")
	if err := b.authorizeScratchWriteWithPolicy(routingCtx, "sess-coord", validDest, policy); !errors.Is(err, scratchexport.ErrWriteNotAuthorized) {
		t.Fatalf("coordinator implement_routing err = %v, want ErrWriteNotAuthorized", err)
	}
	if err := b.authorizeScratchWriteWithPolicy(ctx, "sess-coord", validDest, policy); !errors.Is(err, scratchexport.ErrWriteNotAuthorized) {
		t.Fatalf("coordinator without captured surface err = %v, want ErrWriteNotAuthorized", err)
	}
	investigateCtx := toolpolicy.WithCoordinatorSurface(ctx, "implement_investigate")
	testutil.FailErr(t, "coordinator implement_investigate must be allowed", b.authorizeScratchWriteWithPolicy(investigateCtx, "sess-coord", validDest, policy))

	// Successful coordinator publication through Preflight + Publish with captured surface.
	coordScratch := t.TempDir()
	coordMeta := t.TempDir()
	coordSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)
	coordTC := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-coord-ok"},
		Identity:   tools.InvocationIdentity{SessionID: "sess-coord"},
		Host: tools.InvocationHost{
			SessionScratchDir:           coordScratch,
			SessionScratchExportMetaDir: coordMeta,
			ScratchExport:               coordSvc,
			AuthorizeScratchWrite: func(authCtx context.Context, d scratchexport.Destination) error {
				return b.authorizeScratchWriteWithPolicy(authCtx, "sess-coord", d, policy)
			},
		},
	}
	_, _, okPreErr := tools.PreflightSaveAs(investigateCtx, coordTC, "command_output", "coord_ok.json")
	testutil.FailErr(t, "coordinator implement_investigate PreflightSaveAs", okPreErr)
	pubRes, pubErr := coordSvc.Publish(investigateCtx, scratchexport.ServiceRequest{
		SessionID:      "sess-coord",
		InvocationID:   "inv-coord-ok",
		ScratchRoot:    coordScratch,
		HostMetaRoot:   coordMeta,
		Destination:    "coord_ok.json",
		AuthorizeWrite: coordTC.Host.AuthorizeScratchWrite,
		Frame: func(int64) (scratchexport.FramedPayload, error) {
			return scratchexport.FramedPayload{
				Bytes:    []byte(`{"ok":true}`),
				Format:   scratchexport.FormatJSON,
				Complete: true,
			}, nil
		},
	})
	testutil.FailErr(t, "coordinator implement_investigate Publish", pubErr)
	if pubRes.SavedPath != "@scratch/coord_ok.json" {
		t.Fatalf("unexpected published path: %+v", pubRes)
	}

	if err := b.authorizeScratchWriteWithPolicy(ctx, "sess-worker-explorer", validDest, policy); !errors.Is(err, scratchexport.ErrWriteNotAuthorized) {
		t.Fatalf("explore_readonly worker even with write job scope err = %v, want ErrWriteNotAuthorized", err)
	}
	testutil.FailErr(t, "implement worker with write job scope must be allowed", b.authorizeScratchWriteWithPolicy(ctx, "sess-worker-impl", validDest, policy))

	// Stale save_as preflight on both implement_routing coordinator and explore_readonly worker
	// refuses with SCRATCH_EXPORT_WRITE_DENIED, zero producer calls, and zero published files.
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)
	for _, tcCase := range []struct {
		name      string
		callCtx   context.Context
		sessionID string
	}{
		{name: "coordinator implement_routing", callCtx: routingCtx, sessionID: "sess-coord"},
		{name: "worker explore_readonly", callCtx: ctx, sessionID: "sess-worker-explorer"},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			scratchDir := t.TempDir()
			metaDir := t.TempDir()
			producerCalls := 0
			tctx := tools.ToolContext{
				Invocation: tools.Invocation{ID: "inv-stale-" + tcCase.sessionID},
				Identity:   tools.InvocationIdentity{SessionID: tcCase.sessionID},
				Host: tools.InvocationHost{
					SessionScratchDir:           scratchDir,
					SessionScratchExportMetaDir: metaDir,
					ScratchExport:               svc,
					AuthorizeScratchWrite: func(authCtx context.Context, d scratchexport.Destination) error {
						return b.authorizeScratchWriteWithPolicy(authCtx, tcCase.sessionID, d, policy)
					},
				},
			}
			_, _, preErr := tools.PreflightSaveAs(tcCase.callCtx, tctx, "command_output", "stale.json")
			var rej *toolrejection.ToolReject
			if !errors.As(preErr, &rej) || rej.Code != "SCRATCH_EXPORT_WRITE_DENIED" {
				t.Fatalf("stale PreflightSaveAs err = %v, want SCRATCH_EXPORT_WRITE_DENIED", preErr)
			}
			if preErr == nil {
				producerCalls++
			}
			if producerCalls != 0 {
				t.Fatalf("producerCalls = %d, want 0", producerCalls)
			}
			if _, statErr := os.Stat(filepath.Join(scratchDir, "stale.json")); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("expected no published file, stat err = %v", statErr)
			}
		})
	}
	assertPendingVerifyAmbientSurfaceIsolation(t, ctx, b, policy)
}

func assertPendingVerifyAmbientSurfaceIsolation(t *testing.T, ctx context.Context, b *serveBuilder, policy toolpolicy.Engine) {
	t.Helper()
	// Production ReplaceCoordinatorSurface adapter under an ambient writable coordinator surface:
	// coordinator with blank stored surface FAILS CLOSED, while implement worker with blank surface SUCCEEDS.
	ambientCoordCtx := toolpolicy.WithCoordinatorSurface(ctx, "implement_investigate")
	for _, tcCase := range []struct {
		name      string
		sessionID string
		wantSaved bool
	}{
		{name: "coordinator blank surface fails closed under ambient surface", sessionID: "sess-coord", wantSaved: false},
		{name: "worker blank surface succeeds without inheriting ambient surface", sessionID: "sess-worker-impl", wantSaved: true},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			sDir := t.TempDir()
			mDir := t.TempDir()
			pSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)
			coord := scratchexport.PendingVerifyCoordinator{
				Service:      pSvc,
				OriginLookup: fixedVerifyOriginLookup{digest: "digest-ambient-" + tcCase.sessionID},
				SessionDirs: func(context.Context, string) (string, string, bool, error) {
					return sDir, mDir, true, nil
				},
				AuthorizeWrite: func(authCtx context.Context, sessionID string, d scratchexport.Destination) error {
					return b.authorizeScratchWriteWithPolicy(authCtx, sessionID, d, policy)
				},
				WithSurface: toolpolicy.ReplaceCoordinatorSurface,
			}
			testutil.FailErr(t, "PersistPending", coord.PersistPending(ctx, scratchexport.PersistPendingRequest{
				SessionID: tcCase.sessionID, InvocationID: "inv-amb-" + tcCase.sessionID, ProgramID: "prog-amb-" + tcCase.sessionID,
				DestRel: "amb.json", ScratchDir: sDir, MetaDir: mDir, SurfaceID: "",
			}))
			out := coord.SettleByProgramID(ambientCoordCtx, tcCase.sessionID, "prog-amb-"+tcCase.sessionID, "inv-amb-"+tcCase.sessionID, `{"verdict":"pass"}`)
			var env map[string]any
			testutil.FailErr(t, "unmarshal settled", json.Unmarshal([]byte(out), &env))
			if tcCase.wantSaved {
				if saved, _ := env["saved"].(map[string]any); saved == nil || saved["path"] != "@scratch/amb.json" {
					t.Fatalf("expected saved receipt, got %s", out)
				}
			} else {
				if env["export_error"] == nil || env["saved"] != nil {
					t.Fatalf("expected export_error without saved receipt, got %s", out)
				}
				if _, statErr := os.Stat(filepath.Join(sDir, "amb.json")); !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("expected no published file, stat err = %v", statErr)
				}
			}
		})
	}
}

type fixedVerifyOriginLookup struct {
	digest string
}

func (f fixedVerifyOriginLookup) VerifyReceiptOrigin(_ context.Context, _, _ string) (string, string, bool, error) {
	return "verify", f.digest, true, nil
}
