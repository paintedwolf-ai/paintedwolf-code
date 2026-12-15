package native_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratchexport"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/toolsurface"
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

//nolint:funlen // End-to-end parked verify settlement, late failure, tamper refusal, and restart replay.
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
	// authorized pending metadata BEFORE relinquishing control (WITHOUT duplicating
	// raw verify command/args!), publishes ONCE on settleParked, and preserves
	// the exact first bounded response across duplicate ReceiptResult and restart!
	const cmdSentinel = "VERIFY_SECRET_SENTINEL_9981"
	parkedRaw, invID1, err := invokeVerify(map[string]any{
		"command":        "sleep 0.2 && echo " + cmdSentinel,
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
	// Verify pending-verify metadata does NOT duplicate raw verify commands/arguments!
	pendingMetaRaw, err := os.ReadFile(filepath.Join(metaDir, "pending-verify", parkedDoc.ProgramID+".json"))
	testutil.FailErr(t, "read pending-verify metadata", err)
	if strings.Contains(string(pendingMetaRaw), cmdSentinel) {
		t.Fatalf("pending-verify metadata leaked raw verify command/args sentinel: %s", string(pendingMetaRaw))
	}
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
	if !strings.Contains(string(savedRaw), cmdSentinel) {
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
	if !strings.Contains(settled2, `"export_error"`) || !strings.Contains(settled2, `"SCRATCH_EXPORT_DESTINATION_EXISTS"`) || !strings.Contains(settled2, `"operation_completed":true`) {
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
	// Place a regular file at <metaDir>/pending-verify so PreflightSaveAs succeeds
	// while persistPendingVerifySaveAs fails when creating pending-verify/<id>.json.
	blockedMeta := t.TempDir()
	testutil.FailErr(t, "block pending-verify subdir", os.WriteFile(filepath.Join(blockedMeta, "pending-verify"), []byte("block"), 0o600))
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
}

//nolint:funlen // End-to-end background verify job.output delivery via registered recall.
func TestVerifyBackgroundRecallJobOutputDelivery(t *testing.T) {
	ctx := t.Context()
	f := programtest.New(t, programtest.Options{})
	bgClock := programtest.NewManualClock()
	f.Runtime.Clock = bgClock
	f.Runtime.Parking = nil
	f.Runtime.ParkThreshold = 0

	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	outcomeStore := invocation.NewOutcomeStore(f.Database, t.TempDir())
	exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), invocation.NewScratchExportOutcomeAdapter(outcomeStore))
	f.Runtime.ScratchExport = exportSvc
	f.Runtime.ScratchExportDirs = func(_ context.Context, sessionID string) (string, string, bool, error) {
		if sessionID == f.Session {
			return scratchDir, metaDir, true, nil
		}
		return "", "", false, nil
	}
	f.Runtime.AuthorizeScratchWrite = func(context.Context, string, scratchexport.Destination) error { return nil }

	verifyTool := &native.VerifyTool{Programs: f.Runtime}
	testutil.FailErr(t, "register verify", f.Runtime.Registry.Register("verify", verifyTool.Run))

	startedPath := filepath.Join(f.Dir, "verify-bg.started")
	gatePath := filepath.Join(f.Dir, "verify-bg.gate")
	t.Cleanup(func() { _ = os.WriteFile(gatePath, []byte("cleanup\n"), 0o600) })

	type bgStartRes struct {
		raw string
		err error
	}
	bgCh := make(chan bgStartRes, 1)
	go func() {
		raw, runErr := f.Invoke(t, ctx, "verify", map[string]any{
			"command": "sh -c 'touch verify-bg.started; while [ ! -f verify-bg.gate ]; do sleep 0.02; done; echo verify-bg-ok'",
			"save_as": "verify-bg.json",
		}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Host.SessionScratchDir = scratchDir
			tc.Host.SessionScratchExportMetaDir = metaDir
			tc.Host.ScratchExport = exportSvc
			tc.Host.AuthorizeScratchWrite = func(context.Context, scratchexport.Destination) error { return nil }
			return f.Runtime.Executor.Invoke(runCtx, "verify", args, tc)
		})
		bgCh <- bgStartRes{raw: raw, err: runErr}
	}()

	// Wait deterministically for the verify process to start AND arm its
	// foreground wait budget timer (surfacing any early command exit/error
	// immediately), then advance the manual clock past ProgramInlineWait.
	startDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(startDeadline) {
		select {
		case early := <-bgCh:
			t.Fatalf("verify exited before background continuation: err=%v raw=%s", early.err, early.raw)
		default:
		}
		if _, statErr := os.Stat(startedPath); statErr == nil && bgClock.Pending() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, statErr := os.Stat(startedPath); statErr != nil {
		t.Fatalf("background verify command did not start: %v", statErr)
	}
	bgClock.Advance(toolcontract.ProgramInlineWait + time.Millisecond)

	var bgStart bgStartRes
	select {
	case bgStart = <-bgCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for verify background continuation after advancing ProgramInlineWait")
	}
	testutil.FailErr(t, "VerifyTool.Run backgrounded", bgStart.err)
	var bgDoc command.RunningProgramResult
	testutil.FailErr(t, "unmarshal backgrounded verify", json.Unmarshal([]byte(bgStart.raw), &bgDoc))
	if bgDoc.Handle == "" {
		t.Fatalf("expected background job handle after ProgramInlineWait, got: %s", bgStart.raw)
	}
	if !strings.Contains(bgStart.raw, `"save_as_pending"`) {
		t.Fatalf("expected save_as_pending on backgrounded verify start receipt, got: %s", bgStart.raw)
	}

	// Wire registered recall tool with real job.output view binding and turn reach
	// (confirming retired standalone command_output is NOT registered).
	recallReg := tools.NewDefaultRegistry()
	recallSvc := recall.NewService(f.Database, "")
	recallSvc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(recallSvc.RecordRegistry()))
	recallSvc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error {
		return nil
	})
	testutil.FailErr(t, "BindRecallDomainViews", native.BindRecallDomainViews(recallSvc, native.DomainViewBindings{
		JobOutput: (&command.CommandOutputTool{Registry: f.Runtime.Supervisor.Background}).Run,
	}))
	testutil.FailErr(t, "RegisterRecallTool", native.RegisterRecallTool(recallReg, recallSvc))
	if _, ok := recallReg.Definition("command_output"); ok {
		t.Fatal("retired standalone command_output must not be registered")
	}

	offered := []string{"recall"}
	plan := toolsurface.Compile(offered, nil)
	makeRecallCtx := func(grants map[string]bool) (context.Context, tools.ToolContext) {
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: f.Session, ProjectID: testdbseed.DefaultProjectID},
			Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: f.Dir, IsPrimary: true}}},
			Turn: tools.InvocationTurn{
				TurnOfferedToolNames: offered,
				TurnToolPlan:         plan,
				RecallViewGrants:     grants,
				TurnRootCount:        1,
				TurnRootCountKnown:   true,
			},
		}
		return toolreach.WithRequest(ctx, tools.TurnReach(tc)), tc
	}
	recallCtx, recallTC := makeRecallCtx(map[string]bool{"job.output": true})
	deniedCtx, deniedTC := makeRecallCtx(nil)

	jobOutputArgs := map[string]any{
		"record": map[string]any{
			"view":   "job.output",
			"params": map[string]any{"handle": bgDoc.Handle, "cursor": "0"},
		},
	}

	// View-reach negative control: without job.output grant, recall refuses.
	if _, denyErr := recallReg.Run(deniedCtx, recall.ToolName, jobOutputArgs, deniedTC); toolrejection.AsToolReject(denyErr) == nil {
		t.Fatalf("expected structured refusal when job.output view is not granted, got %v", denyErr)
	}

	type nestedSavedEnvelope struct {
		Saved *scratchexport.SavedSummary `json:"saved"`
		Tool  string                      `json:"tool"`
	}
	type jobOutputData struct {
		Running      bool                 `json:"running"`
		SaveAsResult *nestedSavedEnvelope `json:"save_as_result"`
	}
	decodeJobOutputRecord := func(raw string) jobOutputData {
		t.Helper()
		var wrap struct {
			Record *struct {
				View   string        `json:"view"`
				Status string        `json:"status"`
				Data   jobOutputData `json:"data"`
			} `json:"record"`
		}
		testutil.FailErr(t, "unmarshal structured recall job.output", json.Unmarshal([]byte(raw), &wrap))
		if wrap.Record == nil || wrap.Record.View != "job.output" || wrap.Record.Status != "ok" {
			t.Fatalf("unexpected recall record envelope: %s", raw)
		}
		return wrap.Record.Data
	}

	// While gate is closed, recall job.output reports running=true with no save_as_result.
	rawRunning, err := recallReg.Run(recallCtx, recall.ToolName, jobOutputArgs, recallTC)
	testutil.FailErr(t, "recall job.output while running", err)
	runningData := decodeJobOutputRecord(rawRunning)
	if !runningData.Running {
		t.Fatalf("expected running=true before releasing gate, got: %s", rawRunning)
	}
	if runningData.SaveAsResult != nil {
		t.Fatalf("unexpected save_as_result before background job settled: %s", rawRunning)
	}

	// Release gate so the background verify job completes deterministically, then
	// observe structured save_as_result in the nested recall record (first AND duplicate read).
	testutil.FailErr(t, "write release gate", os.WriteFile(gatePath, []byte("go\n"), 0o600))
	var settled1 *jobOutputData
	var rawSettled1 string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		bgClock.Advance(50 * time.Millisecond)
		rawOut, outErr := recallReg.Run(recallCtx, recall.ToolName, jobOutputArgs, recallTC)
		testutil.FailErr(t, "recall job.output poll", outErr)
		data := decodeJobOutputRecord(rawOut)
		if !data.Running {
			settled1 = &data
			rawSettled1 = rawOut
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if settled1 == nil {
		t.Fatal("background verify job did not settle after releasing gate")
	}
	if settled1.SaveAsResult == nil || settled1.SaveAsResult.Saved == nil ||
		settled1.SaveAsResult.Saved.Path != "@scratch/verify-bg.json" ||
		settled1.SaveAsResult.Saved.RelPath != "verify-bg.json" ||
		!settled1.SaveAsResult.Saved.Complete {
		t.Fatalf("settled recall job.output nested save_as_result invalid: %s", rawSettled1)
	}
	rawSettled2, err := recallReg.Run(recallCtx, recall.ToolName, jobOutputArgs, recallTC)
	testutil.FailErr(t, "duplicate recall job.output read", err)
	settled2 := decodeJobOutputRecord(rawSettled2)
	if !reflect.DeepEqual(settled2.SaveAsResult, settled1.SaveAsResult) {
		t.Fatalf("duplicate recall job.output save_as_result diverged:\nfirst:  %+v\nsecond: %+v", settled1.SaveAsResult, settled2.SaveAsResult)
	}
	savedBGBytes, err := os.ReadFile(filepath.Join(scratchDir, "verify-bg.json"))
	testutil.FailErr(t, "read settled verify-bg.json", err)
	if !json.Valid(savedBGBytes) || !strings.Contains(string(savedBGBytes), "verify-bg-ok") {
		t.Fatalf("settled verify-bg.json invalid or missing output: %s", string(savedBGBytes))
	}
}

func TestVerifyPendingRestartPreservesConfiguredSpillCeiling(t *testing.T) {
	ctx := t.Context()
	f := programtest.New(t, programtest.Options{})
	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	outcomeStore := invocation.NewOutcomeStore(f.Database, t.TempDir())
	exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), invocation.NewScratchExportOutcomeAdapter(outcomeStore))
	f.Runtime.ScratchExport = exportSvc
	f.Runtime.ScratchExportDirs = func(_ context.Context, sessionID string) (string, string, bool, error) {
		if sessionID == f.Session {
			return scratchDir, metaDir, true, nil
		}
		return "", "", false, nil
	}
	f.Runtime.AuthorizeScratchWrite = func(context.Context, string, scratchexport.Destination) error { return nil }

	verifyContract, ok := toolcontract.Lookup("verify")
	if !ok {
		t.Fatal("verify contract missing")
	}
	beginVerifyReceipt := func(msgID, callID string, args map[string]any) *api.InvocationReceipt {
		testutil.FailErr(t, "append assistant tool call "+callID, sessionstore.NewSQL(f.Database).Transcript.AppendMessages(ctx, f.Session, api.Message{
			ID:        msgID,
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: callID, Name: "verify", Args: args}},
		}))
		rec, err := f.Runtime.Recorder.Begin(ctx, invocation.Start{
			ProjectID:          testdbseed.DefaultProjectID,
			SessionID:          f.Session,
			AssistantMessageID: msgID,
			ToolCallID:         callID,
			ToolName:           "verify",
			Contract:           verifyContract,
			Args:               args,
		})
		testutil.FailErr(t, "Begin verify receipt "+callID, err)
		return rec
	}

	// Seed a real verify invocation receipt, then persist a pending verify
	// binding with a SMALL configured spill ceiling (128 bytes) and settle via
	// SettleByProgramID (simulating restart with no in-memory state).
	args := map[string]any{"command": "echo big-verify-output", "save_as": "verify-small-cap.json"}
	rec := beginVerifyReceipt("asst-small-cap", "call-small-cap", args)

	coord := scratchexport.PendingVerifyCoordinator{
		Service:        exportSvc,
		OriginLookup:   invocation.NewReceiptOriginReader(f.Database),
		SessionDirs:    f.Runtime.ScratchExportDirs,
		AuthorizeWrite: f.Runtime.AuthorizeScratchWrite,
	}
	testutil.FailErr(t, "PersistPending with small ceiling", coord.PersistPending(ctx, scratchexport.PersistPendingRequest{
		SessionID:    f.Session,
		InvocationID: rec.ID,
		ProgramID:    "prog-small-cap",
		DestRel:      "verify-small-cap.json",
		ScratchDir:   scratchDir,
		MetaDir:      metaDir,
		SpillCeiling: 128,
	}))

	// Verify persisted binding actually carries SpillCeiling == 128 on disk.
	loaded, found, err := scratchexport.LoadPendingVerifyBinding(metaDir, "prog-small-cap")
	testutil.FailErr(t, "LoadPendingVerifyBinding", err)
	if !found || loaded.SpillCeiling != 128 {
		t.Fatalf("persisted pending binding lost SpillCeiling: found=%v rec=%+v", found, loaded)
	}

	// Settle across restart with an oversized whole verify envelope (> 128 bytes):
	// must refuse atomically with SCRATCH_EXPORT_RECORD_TOO_LARGE without publishing any scratch file!
	oversizedSettled := `{"program_id":"prog-small-cap","state":"completed","status":0,"stdout":"` + strings.Repeat("v", 256) + `","truncated":false}`
	settledOut := coord.SettleByProgramID(ctx, f.Session, "prog-small-cap", rec.ID, oversizedSettled)
	if !strings.Contains(settledOut, `"export_error"`) || !strings.Contains(settledOut, `"SCRATCH_EXPORT_RECORD_TOO_LARGE"`) || !strings.Contains(settledOut, `"operation_completed":true`) {
		t.Fatalf("oversized verify envelope across restart did not fail atomically with SCRATCH_EXPORT_RECORD_TOO_LARGE: %s", settledOut)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "verify-small-cap.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("oversized verify envelope published a scratch file despite configured 128-byte ceiling: %v", statErr)
	}

	// Normal ceiling complete envelope across restart: verify complete=true on
	// BOTH initial settlement AND replay (789).
	argsOK := map[string]any{"command": "echo ok-verify-output", "save_as": "verify-complete-cap.json"}
	recOK := beginVerifyReceipt("asst-complete-cap", "call-complete-cap", argsOK)
	testutil.FailErr(t, "PersistPending normal ceiling", coord.PersistPending(ctx, scratchexport.PersistPendingRequest{
		SessionID:    f.Session,
		InvocationID: recOK.ID,
		ProgramID:    "prog-complete-cap",
		DestRel:      "verify-complete-cap.json",
		ScratchDir:   scratchDir,
		MetaDir:      metaDir,
		SpillCeiling: 1 << 20,
	}))
	completeSettled := `{"program_id":"prog-complete-cap","state":"completed","status":0,"stdout":"ok-verify-output\n","truncated":false}`
	firstOut := coord.SettleByProgramID(ctx, f.Session, "prog-complete-cap", recOK.ID, completeSettled)
	replayOut := coord.SettleByProgramID(ctx, f.Session, "prog-complete-cap", recOK.ID, completeSettled)
	var firstEnv, replayEnv struct {
		Saved *struct {
			Path     string `json:"path"`
			Complete bool   `json:"complete"`
		} `json:"saved"`
	}
	testutil.FailErr(t, "decode first settled envelope", json.Unmarshal([]byte(firstOut), &firstEnv))
	testutil.FailErr(t, "decode replay settled envelope", json.Unmarshal([]byte(replayOut), &replayEnv))
	if firstEnv.Saved == nil || !firstEnv.Saved.Complete || firstEnv.Saved.Path != "@scratch/verify-complete-cap.json" {
		t.Fatalf("initial complete verify settlement did not report complete=true: %s", firstOut)
	}
	if replayEnv.Saved == nil || !replayEnv.Saved.Complete || replayOut != firstOut {
		t.Fatalf("replayed complete verify settlement lost complete=true or diverged:\nfirst:  %s\nreplay: %s", firstOut, replayOut)
	}
}

type refusingParking struct {
	calls  atomic.Int32
	called chan struct{}
	onPark func()
}

func (p *refusingParking) ParkProgram(context.Context, tools.ToolContext, tools.ProgramPark) (tools.ParkedProgram, error) {
	p.calls.Add(1)
	if p.onPark != nil {
		p.onPark()
	}
	select {
	case p.called <- struct{}{}:
	default:
	}
	return nil, tools.ErrParkUnavailable
}

//nolint:funlen // Exercises both failed-persist and transient-fail-then-succeed refused-park fallbacks deterministically.
func TestVerifyRefusedParkWithFailedPersistFallsBackToContinueProgramExportError(t *testing.T) {
	ctx := t.Context()
	runCase := func(t *testing.T, name string, permanentBlock bool, dest string) {
		t.Helper()
		f := programtest.New(t, programtest.Options{})
		bgClock := programtest.NewManualClock()
		scratchDir := t.TempDir()
		metaDir := t.TempDir()
		blockerPath := filepath.Join(metaDir, "pending-verify")
		// Block pending-verify before the first parkProgram attempt in BOTH cases
		// so the first persistPendingVerify fails; in the fallback-settle case,
		// onPark unblocks it right before returning ErrParkUnavailable so
		// continueProgram's fallback persistence succeeds and settles once.
		testutil.FailErr(t, "block pending-verify subdir", os.WriteFile(blockerPath, []byte("block"), 0o600))

		parker := &refusingParking{called: make(chan struct{}, 1)}
		if !permanentBlock {
			parker.onPark = func() { _ = os.Remove(blockerPath) }
		}
		f.Runtime.Clock = bgClock
		f.Runtime.Parking = parker

		outcomeStore := invocation.NewOutcomeStore(f.Database, t.TempDir())
		exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), invocation.NewScratchExportOutcomeAdapter(outcomeStore))
		f.Runtime.ScratchExport = exportSvc
		f.Runtime.ScratchExportDirs = func(_ context.Context, sessionID string) (string, string, bool, error) {
			if sessionID == f.Session {
				return scratchDir, metaDir, true, nil
			}
			return "", "", false, nil
		}
		f.Runtime.AuthorizeScratchWrite = func(context.Context, string, scratchexport.Destination) error { return nil }

		verifyTool := &native.VerifyTool{Programs: f.Runtime}
		testutil.FailErr(t, "register verify", f.Runtime.Registry.Register("verify", verifyTool.Run))

		startedPath := filepath.Join(f.Dir, name+".started")
		gatePath := filepath.Join(f.Dir, name+".gate")
		t.Cleanup(func() { _ = os.WriteFile(gatePath, []byte("cleanup\n"), 0o600) })

		type runRes struct {
			raw string
			err error
		}
		resCh := make(chan runRes, 1)
		go func() {
			raw, err := f.Invoke(t, ctx, "verify", map[string]any{
				"command":        "sh -c 'touch " + name + ".started; while [ ! -f " + name + ".gate ]; do sleep 0.02; done; echo " + name + "-ok'",
				"save_as":        dest,
				"until_complete": true,
			}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				tc.Host.SessionScratchDir = scratchDir
				tc.Host.SessionScratchExportMetaDir = metaDir
				tc.Host.ScratchExport = exportSvc
				tc.Host.AuthorizeScratchWrite = func(context.Context, scratchexport.Destination) error { return nil }
				return f.Runtime.Executor.Invoke(runCtx, "verify", args, tc)
			})
			resCh <- runRes{raw: raw, err: err}
		}()

		startDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(startDeadline) {
			select {
			case early := <-resCh:
				t.Fatalf("%s: verify exited before starting command: raw=%s err=%v", name, early.raw, early.err)
			default:
			}
			if _, statErr := os.Stat(startedPath); statErr == nil {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if _, statErr := os.Stat(startedPath); statErr != nil {
			t.Fatalf("%s: verify command did not start before deadline: %v", name, statErr)
		}

		// Advance past ProgramInlineWait so attend enters the until_complete park
		// path, observes ParkProgram refusal, and falls through to continueProgram.
		bgClock.Advance(toolcontract.ProgramInlineWait + time.Second)
		select {
		case <-parker.called:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: ParkProgram was never invoked (calls=%d)", name, parker.calls.Load())
		}
		if parker.calls.Load() < 1 {
			t.Fatalf("%s: expected ParkProgram refusal call, got %d", name, parker.calls.Load())
		}

		got := testutil.Receive(t, name+" running response after refused park", resCh)
		testutil.FailErr(t, name+" verify refused park fallback", got.err)

		var running command.RunningProgramResult
		testutil.FailErr(t, name+" decode running result", json.Unmarshal([]byte(got.raw), &running))
		if running.State != "running" || running.Handle == "" {
			t.Fatalf("%s: expected running state with handle, got: %s", name, got.raw)
		}
		if permanentBlock {
			if !strings.Contains(got.raw, `"export_error"`) ||
				!strings.Contains(got.raw, `"operation_completed":false`) ||
				strings.Contains(got.raw, `"save_as_pending"`) ||
				strings.Contains(got.raw, metaDir) ||
				strings.Contains(got.raw, scratchDir) {
				t.Fatalf("%s: failed-persist refused park must report export_error (operation_completed=false) without save_as_pending or host paths: %s", name, got.raw)
			}
		} else {
			if !strings.Contains(got.raw, `"save_as_pending"`) || strings.Contains(got.raw, `"export_error"`) {
				t.Fatalf("%s: successful fallback persist after refused park must report save_as_pending without export_error: %s", name, got.raw)
			}
		}

		// Release gate and await actual background job settlement BEFORE checking
		// publication state on disk.
		testutil.FailErr(t, name+" release gate", os.WriteFile(gatePath, []byte("go\n"), 0o600))
		settleDeadline := time.Now().Add(5 * time.Second)
		settled := false
		for time.Now().Before(settleDeadline) {
			known, isRunning := f.Background.State(f.Session, running.Handle)
			if known && !isRunning {
				settled = true
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !settled {
			t.Fatalf("%s: background verify job %s did not settle after releasing gate", name, running.Handle)
		}

		destAbs := filepath.Join(scratchDir, dest)
		if permanentBlock {
			if _, statErr := os.Lstat(destAbs); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("%s: failed persist published scratch file after settlement: %v", name, statErr)
			}
		} else {
			savedBytes, err := os.ReadFile(destAbs)
			testutil.FailErr(t, name+" read settled scratch export", err)
			if !json.Valid(savedBytes) || !strings.Contains(string(savedBytes), name+"-ok") {
				t.Fatalf("%s: settled scratch export invalid or missing output: %s", name, string(savedBytes))
			}
		}
	}

	runCase(t, "failed-persist", true, "verify-refused-park-fail.json")
	runCase(t, "fallback-settle", false, "verify-refused-park-ok.json")
}
