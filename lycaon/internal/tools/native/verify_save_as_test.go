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
	"sync/atomic"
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

	var authAllowed atomic.Bool
	authAllowed.Store(true)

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
	f.Runtime.AuthorizeScratchWrite = func(_ context.Context, sessionID string, _ scratchexport.Destination) error {
		if sessionID != f.Session || !authAllowed.Load() {
			return scratchexport.ErrWriteNotAuthorized
		}
		return nil
	}

	verifyTool := &native.VerifyTool{Programs: f.Runtime}
	invokeVerifyWithMeta := func(args map[string]any, useMetaDir string) (string, string, error) {
		var capturedInvID string
		out, err := f.Invoke(t, ctx, "verify", args, func(runCtx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
			capturedInvID = tc.Invocation.ID
			tc.Host.SessionScratchDir = scratchDir
			tc.Host.SessionScratchExportMetaDir = useMetaDir
			tc.Host.ScratchExport = svc
			tc.Host.MaxToolSpillBytes = 64 << 20
			tc.Host.AuthorizeScratchWrite = func(_ context.Context, _ scratchexport.Destination) error {
				if !authAllowed.Load() {
					return scratchexport.ErrWriteNotAuthorized
				}
				return nil
			}
			return verifyTool.Run(runCtx, callArgs, tc)
		})
		return out, capturedInvID, err
	}
	invokeVerify := func(args map[string]any) (string, string, error) {
		return invokeVerifyWithMeta(args, metaDir)
	}

	// 1. Normal VerifyTool.Run parks past ParkThreshold, persists genuinely
	// authorized pending metadata BEFORE relinquishing control, publishes ONCE
	// on settleParked, and preserves the exact first bounded response across
	// duplicate ReceiptResult and restart!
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

	// Duplicate ReceiptResult calls against the genuinely persisted pending record
	// MUST return the exact first bounded response (NOT a bare program result!).
	receiptOut1, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDoc.ProgramID)
	testutil.FailErr(t, "ReceiptResult 1 on parked verify", err)
	receiptOut2, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDoc.ProgramID)
	testutil.FailErr(t, "ReceiptResult 2 on parked verify", err)
	if receiptOut1 != settled1 || receiptOut2 != settled1 {
		t.Fatalf("duplicate ReceiptResult lost first bounded response:\nsettled: %s\nrec1:    %s\nrec2:    %s", settled1, receiptOut1, receiptOut2)
	}

	// Revoked/read-only authority at restart fails closed without exposing raw host paths!
	authAllowed.Store(false)
	revokedOut, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDoc.ProgramID)
	testutil.FailErr(t, "ReceiptResult with revoked authority", err)
	if !strings.Contains(revokedOut, `"SCRATCH_EXPORT_WRITE_DENIED"`) || strings.Contains(revokedOut, scratchDir) || strings.Contains(revokedOut, metaDir) {
		t.Fatalf("revoked authority must fail closed without leaking host paths: %s", revokedOut)
	}
	authAllowed.Store(true)

	// Restart replay via fresh OutcomeStore returns the exact settled response.
	freshSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), invocation.NewScratchExportOutcomeAdapter(invocation.NewOutcomeStore(f.Database, dataDir)))
	_, replayed1, found1, err := freshSvc.LookupReplay(ctx, f.Session, invID1, scratchDir, metaDir, "verify-parked.json", func(context.Context, scratchexport.Destination) error { return nil })
	testutil.FailErr(t, "restart LookupReplay parked verify", err)
	if !found1 || !replayed1.Succeeded || replayed1.ResponseBody != settled1 {
		t.Fatalf("restart replay mismatch: found=%v out=%+v", found1, replayed1)
	}

	// 2. Late publication failure on parked verify settlement surfaces visibly
	// alongside the completed operation outcome AND stays preserved across
	// duplicate ReceiptResult calls!
	parkedRaw2, _, err := invokeVerify(map[string]any{
		"command":        "sleep 0.25 && echo verify-late-collision",
		"save_as":        "verify-collision.json",
		"until_complete": true,
	})
	testutil.FailErr(t, "VerifyTool.Run parked collision", err)
	if !strings.Contains(parkedRaw2, `"parked"`) {
		t.Fatalf("expected parked response for collision test, got: %s", parkedRaw2)
	}
	var parkedDoc2 command.ParkedProgramResult
	testutil.FailErr(t, "unmarshal parked collision", json.Unmarshal([]byte(parkedRaw2), &parkedDoc2))
	// Create collision AFTER verify parked, BEFORE it completes!
	testutil.FailErr(t, "seed late collision", os.WriteFile(filepath.Join(scratchDir, "verify-collision.json"), []byte("preexisting"), 0o600))
	lease2 := parking.lastLease()
	settled2 := testutil.Receive(t, "parked verify with late collision settles", lease2.settled)
	if !strings.Contains(settled2, `"export_error"`) || !strings.Contains(settled2, `"SCRATCH_EXPORT_EXISTS"`) || !strings.Contains(settled2, `"operation_completed":true`) {
		t.Fatalf("late settlement failure must be visible alongside completed outcome: %s", settled2)
	}
	if strings.Contains(settled2, scratchDir) || strings.Contains(settled2, metaDir) {
		t.Fatalf("late settlement diagnostic leaked raw host path: %s", settled2)
	}
	stillThere, err := os.ReadFile(filepath.Join(scratchDir, "verify-collision.json"))
	testutil.FailErr(t, "read pre-existing collision file", err)
	if string(stillThere) != "preexisting" {
		t.Fatalf("late collision clobbered pre-existing file: %q", string(stillThere))
	}
	// Duplicate ReceiptResult preserves the exact late export_error response!
	dupCollisionOut, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDoc2.ProgramID)
	testutil.FailErr(t, "duplicate ReceiptResult after late collision", err)
	if dupCollisionOut != settled2 {
		t.Fatalf("duplicate ReceiptResult lost late export_error:\ngot:  %s\nwant: %s", dupCollisionOut, settled2)
	}

	// 3. Different valid destination with the same session/program/invocation IDs
	// in the persisted pending record MUST fail closed against invocation_receipts.args_digest!
	tamperedDestPath := filepath.Join(metaDir, "pending-verify", parkedDoc.ProgramID+".json")
	tamperedDestRaw, err := json.Marshal(map[string]any{
		"session_id":    f.Session,
		"invocation_id": invID1,
		"program_id":    parkedDoc.ProgramID,
		"dest_rel":      "other-valid-dest.json",
		"original_args": map[string]any{
			"command":        "sleep 0.2 && echo verify-parked-ok",
			"save_as":        "other-valid-dest.json",
			"until_complete": true,
		},
	})
	testutil.FailErr(t, "marshal tampered destination pending record", err)
	testutil.FailErr(t, "write tampered destination pending record", os.WriteFile(tamperedDestPath, tamperedDestRaw, 0o600))
	diffDestOut, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDoc.ProgramID)
	testutil.FailErr(t, "ReceiptResult with different valid destination", err)
	if !strings.Contains(diffDestOut, `"SCRATCH_EXPORT_WRITE_DENIED"`) {
		t.Fatalf("different valid destination with same IDs must fail closed: %s", diffDestOut)
	}

	// 4. Mismatched occurrence identity in persisted pending record fails closed!
	tamperedRaw, err := json.Marshal(map[string]any{
		"session_id":    f.Session,
		"invocation_id": "wrong-occurrence-id",
		"program_id":    parkedDoc.ProgramID,
		"dest_rel":      "verify-parked.json",
	})
	testutil.FailErr(t, "marshal tampered pending record", err)
	testutil.FailErr(t, "write tampered pending record", os.WriteFile(tamperedDestPath, tamperedRaw, 0o600))
	mismatchOut, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDoc.ProgramID)
	testutil.FailErr(t, "ReceiptResult with mismatched occurrence", err)
	if !strings.Contains(mismatchOut, `"SCRATCH_EXPORT_WRITE_DENIED"`) {
		t.Fatalf("mismatched occurrence must fail closed: %s", mismatchOut)
	}

	// 5. Previously denied settlement CANNOT become a later successful write
	// even if write policy is subsequently re-enabled!
	parkedDeniedRaw, _, err := invokeVerify(map[string]any{
		"command":        "sleep 0.2 && echo verify-denied-terminal",
		"save_as":        "verify-denied-terminal.json",
		"until_complete": true,
	})
	testutil.FailErr(t, "VerifyTool.Run parked for terminal denial", err)
	var parkedDeniedDoc command.ParkedProgramResult
	testutil.FailErr(t, "unmarshal parked denied", json.Unmarshal([]byte(parkedDeniedRaw), &parkedDeniedDoc))
	authAllowed.Store(false)
	leaseDenied := parking.lastLease()
	settledDenied := testutil.Receive(t, "parked denied verify settles", leaseDenied.settled)
	if !strings.Contains(settledDenied, `"SCRATCH_EXPORT_WRITE_DENIED"`) {
		t.Fatalf("expected SCRATCH_EXPORT_WRITE_DENIED on revoked settlement: %s", settledDenied)
	}
	// Now re-enable policy: ReceiptResult MUST replay the recorded denial and MUST NOT write!
	authAllowed.Store(true)
	replayedDenied, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDeniedDoc.ProgramID)
	testutil.FailErr(t, "ReceiptResult after policy re-enabled", err)
	if !strings.Contains(replayedDenied, `"SCRATCH_EXPORT_WRITE_DENIED"`) || strings.Contains(replayedDenied, `"saved"`) {
		t.Fatalf("previously denied settlement became a successful write after policy change: %s", replayedDenied)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "verify-denied-terminal.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("denied settlement wrote scratch file after policy change: %v", statErr)
	}

	// 6. Interrupted persistence of pending record BEFORE relinquishing control:
	// reports actual parked state + export_error with operation_completed=false,
	// NO save_as_pending promise, and NO raw host paths!
	blockedMeta := filepath.Join(t.TempDir(), "not-a-dir")
	testutil.FailErr(t, "create blocking file for metaDir", os.WriteFile(blockedMeta, []byte("block"), 0o600))
	parkedFailRaw, _, err := invokeVerifyWithMeta(map[string]any{
		"command":        "sleep 0.15 && echo verify-persist-fail",
		"save_as":        "verify-persist-fail.json",
		"until_complete": true,
	}, blockedMeta)
	testutil.FailErr(t, "VerifyTool.Run with unwritable metaDir", err)
	if !strings.Contains(parkedFailRaw, `"export_error"`) ||
		!strings.Contains(parkedFailRaw, `"operation_completed":false`) ||
		strings.Contains(parkedFailRaw, `"save_as_pending"`) ||
		strings.Contains(parkedFailRaw, blockedMeta) ||
		strings.Contains(parkedFailRaw, scratchDir) {
		t.Fatalf("interrupted pending persistence must report running state + operation_completed=false without save_as_pending or host paths: %s", parkedFailRaw)
	}

	// 7. Actual background command_output delivery preserves bounded SaveAsResult
	// across duplicate reads when a verify call continues as a background job!
	f.Runtime.Parking = nil
	f.Runtime.ParkThreshold = 15 * time.Millisecond
	bgRaw, _, err := invokeVerify(map[string]any{
		"command": "sleep 0.2 && echo verify-bg-ok",
		"save_as": "verify-bg.json",
	})
	testutil.FailErr(t, "VerifyTool.Run backgrounded", err)
	var bgDoc command.RunningProgramResult
	testutil.FailErr(t, "unmarshal backgrounded verify", json.Unmarshal([]byte(bgRaw), &bgDoc))
	if bgDoc.Handle == "" {
		t.Fatalf("expected background job handle, got: %s", bgRaw)
	}
	// Poll command_output until background job exits, then verify SaveAsResult on
	// first settled delivery AND duplicate read!
	outTool := &command.CommandOutputTool{Registry: f.Runtime.Supervisor.Background}
	var bgOut1 string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rawOut, outErr := f.Invoke(t, ctx, "command_output", map[string]any{"handle": bgDoc.Handle}, outTool.Run)
		testutil.FailErr(t, "command_output poll", outErr)
		if strings.Contains(rawOut, `"running":false`) {
			bgOut1 = rawOut
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(bgOut1, `"save_as_result"`) || !strings.Contains(bgOut1, `"@scratch/verify-bg.json"`) {
		t.Fatalf("actual background command_output delivery missing SaveAsResult: %s", bgOut1)
	}
	bgOut2, err := f.Invoke(t, ctx, "command_output", map[string]any{"handle": bgDoc.Handle}, outTool.Run)
	testutil.FailErr(t, "duplicate command_output read", err)
	if !strings.Contains(bgOut2, `"save_as_result"`) || !strings.Contains(bgOut2, `"@scratch/verify-bg.json"`) {
		t.Fatalf("duplicate background command_output delivery lost SaveAsResult: %s", bgOut2)
	}
}
