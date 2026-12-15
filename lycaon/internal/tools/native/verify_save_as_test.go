package native_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type verifyOutcomeStore struct {
	mu      sync.Mutex
	records map[string]scratchexport.ExportOutcome
}

func (s *verifyOutcomeStore) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[sessionID+"\x00"+invocationID] = outcome
	return nil
}

func (s *verifyOutcomeStore) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[sessionID+"\x00"+invocationID]
	return rec, ok, nil
}

func TestVerifySaveAsRealExecutionCountCustodyParkedGuardReplayAndLateFailure(t *testing.T) {
	f := programtest.New(t, programtest.Options{Tools: []string{"verify"}})
	scratchDir := t.TempDir()
	hostMetaDir := t.TempDir()
	outcomes := &verifyOutcomeStore{records: make(map[string]scratchexport.ExportOutcome)}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	countExecutions := func() int {
		t.Helper()
		var n int
		testutil.FailErr(t, "count invocation_programs", f.Database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM invocation_programs").Scan(&n))
		return n
	}

	tool := &native.VerifyTool{
		Programs:        f.Runtime,
		DeclaredCommand: func(string) string { return "printf 'verify-ok'" },
	}

	var replayInvID string
	var capturedInvID string
	var curMaxSpill int
	var curOut *tools.ToolInvocationOut
	f.Configure = func(tc *tools.ToolContext) {
		if replayInvID != "" {
			tc.Invocation.ID = replayInvID
		} else {
			capturedInvID = tc.Invocation.ID
		}
		tc.Effects.Out = curOut
		tc.Host.SessionScratchDir = scratchDir
		tc.Host.SessionScratchExportMetaDir = hostMetaDir
		tc.Host.ScratchExport = svc
		tc.Host.MaxToolSpillBytes = curMaxSpill
		tc.Host.AuthorizeScratchWrite = func(context.Context, scratchexport.Destination) error { return nil }
	}

	// 1. Preflight traversal refusal rejects BEFORE executing verify (0 persistent execution records).
	replayInvID, curMaxSpill, curOut = "", 64<<20, &tools.ToolInvocationOut{}
	_, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "../escape.json"}, tool.Run)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != "SCRATCH_EXPORT_INVALID_DESTINATION" {
		t.Fatalf("traversal err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
	}
	if n := countExecutions(); n != 0 {
		t.Fatalf("preflight refusal recorded %d execution(s), want 0", n)
	}

	// 2. Single synchronous verify run exports JSON to scratch while preserving
	// out.SourceRun execution receipt and conservative CustodyMixed (opaque subprocess).
	replayInvID, curMaxSpill, curOut = "", 64<<20, &tools.ToolInvocationOut{}
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify.json"}, tool.Run)
	testutil.FailErr(t, "verify save_as", err)
	if capturedInvID == "" {
		t.Fatalf("expected programtest to mint a host tc.Invocation.ID")
	}
	if n := countExecutions(); n != 1 {
		t.Fatalf("persistent invocation_programs count = %d, want 1", n)
	}
	if curOut.SourceRun == nil || !curOut.SourceRun.IsCheck || curOut.SourceRun.Verdict != api.SourceVerdictPassed {
		t.Fatalf("verify save_as lost execution receipt: %+v", curOut.SourceRun)
	}
	var env struct {
		Tool    string                     `json:"tool"`
		Verdict string                     `json:"verdict"`
		Saved   scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal verify saved envelope", json.Unmarshal([]byte(raw), &env))
	if env.Tool != "verify" || env.Saved.Path != "@scratch/verify.json" || !env.Saved.Complete {
		t.Fatalf("unexpected verify saved envelope: %+v", env)
	}
	savedBytes, err := os.ReadFile(filepath.Join(scratchDir, "verify.json"))
	testutil.FailErr(t, "read verify.json", err)
	if !strings.Contains(string(savedBytes), "verify-ok") {
		t.Fatalf("saved verify.json missing stdout: %s", string(savedBytes))
	}
	assess, err := svc.Inspect(hostMetaDir, scratchDir, f.Session, "verify.json", true)
	testutil.FailErr(t, "inspect verify.json custody", err)
	if !assess.Found || assess.Custody != scratchexport.CustodyMixed || !assess.ExternalUntrusted || assess.ExactMappingValid {
		t.Fatalf("verify.json must bind conservative CustodyMixed + ExternalUntrusted + ExactMappingValid=false: %+v", assess)
	}

	// 3. Same-occurrence replay after removing verify.json returns the recorded
	// bounded response WITHOUT re-executing verify (persistent count stays 1!) or recreating the file!
	testutil.FailErr(t, "remove verify.json", os.Remove(filepath.Join(scratchDir, "verify.json")))
	replayInvID = capturedInvID
	replayed, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify.json"}, tool.Run)
	testutil.FailErr(t, "verify save_as replay", err)
	if replayed != raw {
		t.Fatalf("replayed verify response differed:\ngot:  %s\nwant: %s", replayed, raw)
	}
	if n := countExecutions(); n != 1 {
		t.Fatalf("replay re-executed verify: persistent invocation_programs count = %d, want 1", n)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "verify.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("replay recreated removed verify.json: %v", statErr)
	}

	// 4. Late publication failure (tiny ceiling) preserves the original verify
	// outcome with safe non-rerunning export_error (no raw host paths!) AND keeps
	// out.SourceRun intact; replaying that occurrence returns the recorded bounded
	// response without re-executing verify (persistent count increments only once!).
	execBeforeLate := countExecutions()
	replayInvID, curMaxSpill, curOut = "", 16, &tools.ToolInvocationOut{}
	lateRaw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify-late.json"}, tool.Run)
	testutil.FailErr(t, "verify late publication failure must preserve original outcome", err)
	if !strings.Contains(lateRaw, "verify-ok") || !strings.Contains(lateRaw, `"export_error"`) {
		t.Fatalf("late publication failure lost original verify result or export_error: %s", lateRaw)
	}
	if strings.Contains(lateRaw, scratchDir) || strings.Contains(lateRaw, hostMetaDir) {
		t.Fatalf("verify late export_error leaked raw host path: %s", lateRaw)
	}
	var lateVerifyEnv struct {
		ExportError struct {
			Code               string `json:"code"`
			Path               string `json:"path"`
			OperationCompleted bool   `json:"operation_completed"`
			RerunOperation     bool   `json:"rerun_operation"`
			ExportAction       string `json:"export_action"`
		} `json:"export_error"`
	}
	testutil.FailErr(t, "unmarshal verify late failure", json.Unmarshal([]byte(lateRaw), &lateVerifyEnv))
	if !lateVerifyEnv.ExportError.OperationCompleted || lateVerifyEnv.ExportError.RerunOperation || lateVerifyEnv.ExportError.Path != "@scratch/verify-late.json" {
		t.Fatalf("unexpected verify late export_error: %+v", lateVerifyEnv.ExportError)
	}
	if curOut.SourceRun == nil || curOut.SourceRun.Verdict != api.SourceVerdictPassed {
		t.Fatalf("late publication failure lost execution receipt: %+v", curOut.SourceRun)
	}
	if n := countExecutions(); n != execBeforeLate+1 {
		t.Fatalf("late failure run recorded %d executions, want %d", n, execBeforeLate+1)
	}
	// Replay of the late-failed occurrence returns the recorded bounded outcome
	// without re-executing verify!
	replayInvID = capturedInvID
	lateReplayed, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify-late.json"}, tool.Run)
	testutil.FailErr(t, "verify late failure replay", err)
	if lateReplayed != lateRaw {
		t.Fatalf("replayed late failure differed:\ngot:  %s\nwant: %s", lateReplayed, lateRaw)
	}
	if n := countExecutions(); n != execBeforeLate+1 {
		t.Fatalf("replay of late-failed verify re-executed producer: count=%d want %d", n, execBeforeLate+1)
	}

	// 5. Background/parked verify response must NEVER be published as completed
	// save_as success: preserve handle with pending status and write no scratch file!
	bgTool := &native.VerifyTool{
		Programs:        f.Runtime,
		DeclaredCommand: func(string) string { return "sleep 5 &" },
	}
	replayInvID, curMaxSpill, curOut = "", 64<<20, &tools.ToolInvocationOut{}
	bgRaw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify-bg.json"}, bgTool.Run)
	testutil.FailErr(t, "background verify save_as", err)
	var bgEnv struct {
		ProgramID     string `json:"program_id"`
		SaveAsPending *struct {
			Path   string `json:"path"`
			Status string `json:"status"`
			Handle string `json:"handle"`
		} `json:"save_as_pending"`
		Saved *scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal bg verify response", json.Unmarshal([]byte(bgRaw), &bgEnv))
	if bgEnv.Saved != nil {
		t.Fatalf("background/parked verify must NEVER publish start receipt as completed save_as success: %s", bgRaw)
	}
	if bgEnv.SaveAsPending == nil || bgEnv.SaveAsPending.Status != "pending" || bgEnv.SaveAsPending.Path != "@scratch/verify-bg.json" || bgEnv.SaveAsPending.Handle == "" {
		t.Fatalf("expected save_as_pending with preserved handle, got: %s", bgRaw)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "verify-bg.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("background/parked verify must not write scratch file before settlement: %v", statErr)
	}
}

func TestUnsettledVerifyLifecycleDistinguishesHandlesAndSettledState(t *testing.T) {
	t.Parallel()

	// 1. RunningProgramResult top-level handle is retained AHEAD of ProgramID.
	rawRunning := `{"program_id":"prog-99","state":"running","handle":"job-handle-42"}`
	unsettled, handle := native.UnsettledVerifyLifecycle(rawRunning, tools.ToolContext{
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{
			CommandProgram: &api.CommandProgramReceipt{ID: "prog-99", State: "running"},
		}},
	})
	if !unsettled || handle != "job-handle-42" {
		t.Fatalf("RunningProgramResult: got unsettled=%v handle=%q, want true job-handle-42", unsettled, handle)
	}

	// 2. Authoritative Completion.ResultHandle wins even when raw payload is NOT valid ProgramOutcome JSON!
	unsettled, handle = native.UnsettledVerifyLifecycle(`not-json`, tools.ToolContext{
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{
			Completion:     &api.ToolCompletion{Operation: "verify", State: "parked", ResultHandle: "res-handle-77", ResourceID: "res-id-1"},
			CommandProgram: &api.CommandProgramReceipt{ID: "prog-88", State: "parked"},
		}},
	})
	if !unsettled || handle != "res-handle-77" {
		t.Fatalf("Completion.ResultHandle: got unsettled=%v handle=%q, want true res-handle-77", unsettled, handle)
	}

	// 3. Running Process.Handle marks unsettled when Running==true.
	unsettled, handle = native.UnsettledVerifyLifecycle(`{}`, tools.ToolContext{
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{
			Process: &api.ToolProcessHandle{Handle: "proc-live-5", Running: true},
		}},
	})
	if !unsettled || handle != "proc-live-5" {
		t.Fatalf("Running process: got unsettled=%v handle=%q, want true proc-live-5", unsettled, handle)
	}

	// 4. Fully settled verify with Process.Handle still populated (Running==false)
	// MUST NOT remain pending indefinitely!
	rawSettled := `{"program_id":"prog-55","state":"completed","outcome":"passed","status":0}`
	unsettled, handle = native.UnsettledVerifyLifecycle(rawSettled, tools.ToolContext{
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{
			Process:        &api.ToolProcessHandle{Handle: "proc-done-5", Running: false},
			Completion:     &api.ToolCompletion{Operation: "verify", State: "completed", ResultHandle: "res-done-5"},
			CommandProgram: &api.CommandProgramReceipt{ID: "prog-55", State: "completed"},
		}},
	})
	if unsettled || handle != "" {
		t.Fatalf("settled verify with Running=false must NOT stay pending: got unsettled=%v handle=%q", unsettled, handle)
	}
}

func TestSettlePendingVerifySaveAsPendingThenSingleSettlement(t *testing.T) {
	t.Parallel()
	scratchDir := t.TempDir()
	hostMetaDir := t.TempDir()
	outcomes := &verifyOutcomeStore{records: make(map[string]scratchexport.ExportOutcome)}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	tc := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-verify-async-1"},
		Identity:   tools.InvocationIdentity{SessionID: "sess-async", MessageID: "m1", ToolCallID: "c1"},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: hostMetaDir,
			ScratchExport:               svc,
			MaxToolSpillBytes:           64 << 20,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{
			Completion:     &api.ToolCompletion{Operation: "verify", State: "parked", ResultHandle: "res-async-77"},
			CommandProgram: &api.CommandProgramReceipt{ID: "prog-async-99", State: "parked"},
		}},
	}

	// 1. While still parked: returns pending with distinct ResultHandle (NOT ProgramID) and writes 0 files!
	pendingOut, err := native.SettlePendingVerifySaveAs(context.Background(), tc, "async-verify.json", `{"program_id":"prog-async-99","state":"parked"}`)
	testutil.FailErr(t, "pending settle call", err)
	if !strings.Contains(pendingOut, `"res-async-77"`) || strings.Contains(pendingOut, `"saved"`) {
		t.Fatalf("pending settlement must preserve distinct result handle without publishing saved receipt: %s", pendingOut)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "async-verify.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("pending settlement must not write scratch file: %v", statErr)
	}

	// 2. Once settled (Running=false, Completion.State=completed): writes ONCE to @scratch!
	tc.Effects.Out = &tools.ToolInvocationOut{
		Process:        &api.ToolProcessHandle{Handle: "proc-async-77", Running: false},
		Completion:     &api.ToolCompletion{Operation: "verify", State: "completed", ResultHandle: "res-async-77"},
		CommandProgram: &api.CommandProgramReceipt{ID: "prog-async-99", State: "completed"},
		SourceRun:      &tools.SourceRunCapture{IsCheck: true, Verdict: api.SourceVerdictPassed, ExitCode: 0},
	}
	settledPayload := `{"program_id":"prog-async-99","state":"completed","outcome":"passed","status":0,"stdout":"async-ok"}`
	settledOut, err := native.SettlePendingVerifySaveAs(context.Background(), tc, "async-verify.json", settledPayload)
	testutil.FailErr(t, "eventual single settlement", err)
	if !strings.Contains(settledOut, `"@scratch/async-verify.json"`) || !strings.Contains(settledOut, `"complete":true`) {
		t.Fatalf("expected published saved envelope on settlement: %s", settledOut)
	}
	// Duplicate call replays without clobbering or rewriting.
	dupOut, err := native.SettlePendingVerifySaveAs(context.Background(), tc, "async-verify.json", settledPayload)
	testutil.FailErr(t, "duplicate settlement replay", err)
	if dupOut != settledOut {
		t.Fatalf("duplicate settlement mismatch:\ngot:  %s\nwant: %s", dupOut, settledOut)
	}
}

type testVerifyParkedLease struct {
	leaseID string
	settled chan string
}

func (l *testVerifyParkedLease) LeaseID() string { return l.leaseID }

func (l *testVerifyParkedLease) Settle(_ context.Context, result string, _ error) {
	select {
	case l.settled <- result:
	default:
	}
}

func (l *testVerifyParkedLease) Promote(_ context.Context, _ func() (tools.PromotedProgram, error)) error {
	return nil
}

type testVerifyParking struct {
	mu     sync.Mutex
	leases []*testVerifyParkedLease
}

func (p *testVerifyParking) ParkProgram(_ context.Context, _ tools.ToolContext, park tools.ProgramPark) (tools.ParkedProgram, error) {
	if park.Claim != nil && !park.Claim() {
		return nil, tools.ErrWaitEnded
	}
	lease := &testVerifyParkedLease{
		leaseID: "lease-" + park.ProgramID,
		settled: make(chan string, 1),
	}
	p.mu.Lock()
	p.leases = append(p.leases, lease)
	p.mu.Unlock()
	return lease, nil
}

func (p *testVerifyParking) lastLease() *testVerifyParkedLease {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.leases) == 0 {
		return nil
	}
	return p.leases[len(p.leases)-1]
}

func TestVerifyToolRunParkedSettlementLateFailureAndRestartRecovery(t *testing.T) {
	// Verify declared contract keeps DetachAfterBudget == false (no blanket detach policy change).
	contract, ok := toolcontract.Lookup("verify")
	if !ok || contract.DetachAfterBudget {
		t.Fatalf("verify contract DetachAfterBudget=%v (ok=%v), want false", contract.DetachAfterBudget, ok)
	}

	ctx := t.Context()
	f := programtest.New(t, programtest.Options{})
	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	dataDir := t.TempDir()

	outcomeStore := invocation.NewOutcomeStore(f.Database, dataDir)
	adapter := invocation.NewScratchExportOutcomeAdapter(outcomeStore)
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), adapter)

	parking := &testVerifyParking{}
	f.Runtime.Parking = parking
	f.Runtime.ParkThreshold = 15 * time.Millisecond
	f.Runtime.ScratchExport = svc
	f.Runtime.ScratchExportDirs = func(_ context.Context, sessionID string) (string, string, bool, error) {
		if sessionID == f.Session {
			return scratchDir, metaDir, true, nil
		}
		return "", "", false, nil
	}

	verifyTool := &native.VerifyTool{Programs: f.Runtime}
	invokeVerify := func(args map[string]any) (string, string, error) {
		var capturedInvID string
		out, err := f.Invoke(t, ctx, "verify", args, func(runCtx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
			capturedInvID = tc.Invocation.ID
			tc.Host.SessionScratchDir = scratchDir
			tc.Host.SessionScratchExportMetaDir = metaDir
			tc.Host.ScratchExport = svc
			tc.Host.MaxToolSpillBytes = 64 << 20
			tc.Host.AuthorizeScratchWrite = func(context.Context, scratchexport.Destination) error { return nil }
			return verifyTool.Run(runCtx, callArgs, tc)
		})
		return out, capturedInvID, err
	}

	// 1. Normal VerifyTool.Run parks past ParkThreshold, persists pending metadata
	// BEFORE relinquishing control, publishes ONCE on settleParked, and replays
	// idempotently on restart ReceiptResult / LookupReplay.
	parkedRaw, invID1, err := invokeVerify(map[string]any{
		"command":        "sleep 0.2 && echo verify-parked-ok",
		"save_as":        "verify-parked.json",
		"until_complete": true,
	})
	testutil.FailErr(t, "VerifyTool.Run parked", err)
	if !strings.Contains(parkedRaw, `"parked"`) || strings.Contains(parkedRaw, `"saved"`) {
		t.Fatalf("expected parked pending verify response without saved receipt, got: %s", parkedRaw)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "verify-parked.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("parked verify must not write scratch file before completion: %v", statErr)
	}
	var parkedDoc command.ParkedProgramResult
	testutil.FailErr(t, "unmarshal parked verify", json.Unmarshal([]byte(parkedRaw), &parkedDoc))
	lease1 := parking.lastLease()
	if lease1 == nil {
		t.Fatal("expected ProgramParking lease for parked verify")
	}
	settled1 := testutil.Receive(t, "parked verify settles", lease1.settled)
	if !strings.Contains(settled1, `"@scratch/verify-parked.json"`) || !strings.Contains(settled1, `"complete":true`) {
		t.Fatalf("parked verify settlement missing saved receipt: %s", settled1)
	}
	savedRaw, err := os.ReadFile(filepath.Join(scratchDir, "verify-parked.json"))
	testutil.FailErr(t, "read verify-parked.json", err)
	if !strings.Contains(string(savedRaw), "verify-parked-ok") {
		t.Fatalf("verify-parked.json missing command output: %s", string(savedRaw))
	}
	assess1, err := svc.Inspect(metaDir, scratchDir, f.Session, "verify-parked.json", true)
	testutil.FailErr(t, "Inspect verify-parked.json", err)
	if !assess1.Found || !assess1.ExternalUntrusted || assess1.ExactMappingValid {
		t.Fatalf("unexpected verify custody: %+v", assess1)
	}

	// Restart replay via fresh OutcomeStore returns the exact settled response.
	freshSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), invocation.NewScratchExportOutcomeAdapter(invocation.NewOutcomeStore(f.Database, dataDir)))
	_, replayed1, found1, err := freshSvc.LookupReplay(ctx, f.Session, invID1, scratchDir, metaDir, "verify-parked.json", func(context.Context, scratchexport.Destination) error { return nil })
	testutil.FailErr(t, "restart LookupReplay parked verify", err)
	if !found1 || !replayed1.Succeeded || replayed1.ResponseBody != settled1 {
		t.Fatalf("restart replay mismatch: found=%v out=%+v", found1, replayed1)
	}

	// 2. Late publication failure on parked verify settlement surfaces visibly
	// alongside the completed operation outcome (never silently discarded) and
	// preserves the pre-existing file!
	parkedRaw2, _, err := invokeVerify(map[string]any{
		"command":        "sleep 0.25 && echo verify-late-collision",
		"save_as":        "verify-collision.json",
		"until_complete": true,
	})
	testutil.FailErr(t, "VerifyTool.Run parked collision", err)
	if !strings.Contains(parkedRaw2, `"parked"`) {
		t.Fatalf("expected parked response for collision test, got: %s", parkedRaw2)
	}
	// Create collision AFTER verify parked, BEFORE it completes!
	testutil.FailErr(t, "seed late collision", os.WriteFile(filepath.Join(scratchDir, "verify-collision.json"), []byte("preexisting"), 0o600))
	lease2 := parking.lastLease()
	settled2 := testutil.Receive(t, "parked verify with late collision settles", lease2.settled)
	if !strings.Contains(settled2, `"export_error"`) || !strings.Contains(settled2, `"SCRATCH_EXPORT_EXISTS"`) || !strings.Contains(settled2, `"operation_completed":true`) {
		t.Fatalf("late settlement failure must be visible alongside completed outcome: %s", settled2)
	}
	stillThere, err := os.ReadFile(filepath.Join(scratchDir, "verify-collision.json"))
	testutil.FailErr(t, "read pre-existing collision file", err)
	if string(stillThere) != "preexisting" {
		t.Fatalf("late collision clobbered pre-existing file: %q", string(stillThere))
	}

	// 3. Restart recovery via ProgramRuntime.ReceiptResult settles persisted
	// pending-verify metadata ONCE and replays idempotently on duplicate calls.
	syncRaw, syncInvID, err := invokeVerify(map[string]any{
		"command": "echo verify-restart-ok",
	})
	testutil.FailErr(t, "synchronous verify for restart receipt", err)
	var syncOutcome command.ProgramOutcome
	testutil.FailErr(t, "unmarshal sync verify", json.Unmarshal([]byte(syncRaw), &syncOutcome))
	pendingDoc, err := json.Marshal(map[string]any{
		"session_id":    f.Session,
		"invocation_id": syncInvID,
		"program_id":    syncOutcome.ProgramID,
		"dest_rel":      "verify-restart.json",
		"scratch_dir":   scratchDir,
		"meta_dir":      metaDir,
	})
	testutil.FailErr(t, "marshal pending-verify record", err)
	testutil.FailErr(t, "mkdir pending-verify", os.MkdirAll(filepath.Join(metaDir, "pending-verify"), 0o700))
	testutil.FailErr(t, "write pending-verify record", os.WriteFile(filepath.Join(metaDir, "pending-verify", syncOutcome.ProgramID+".json"), pendingDoc, 0o600))

	receiptOut1, err := f.Runtime.ReceiptResult(ctx, f.Session, syncOutcome.ProgramID)
	testutil.FailErr(t, "ReceiptResult restart settlement", err)
	if !strings.Contains(receiptOut1, `"@scratch/verify-restart.json"`) || !strings.Contains(receiptOut1, `"complete":true`) {
		t.Fatalf("ReceiptResult did not settle pending verify save_as: %s", receiptOut1)
	}
	if _, statErr := os.Stat(filepath.Join(scratchDir, "verify-restart.json")); statErr != nil {
		t.Fatalf("verify-restart.json not created by ReceiptResult: %v", statErr)
	}
	// Duplicate ReceiptResult call must succeed without re-publishing or erroring.
	receiptOut2, err := f.Runtime.ReceiptResult(ctx, f.Session, syncOutcome.ProgramID)
	testutil.FailErr(t, "duplicate ReceiptResult", err)
	if !strings.Contains(receiptOut2, syncOutcome.ProgramID) {
		t.Fatalf("duplicate ReceiptResult lost program outcome: %s", receiptOut2)
	}
}
