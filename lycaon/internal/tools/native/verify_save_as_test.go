package native_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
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

//nolint:funlen // One execution ledger spans refusal, run, replay, and late failure.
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
		tc.Host.AuthorizeScratchWrite = func(context.Context, scratch.Destination) error { return nil }
	}

	// 1. Preflight traversal refusal rejects before executing verify (0 persistent execution records).
	replayInvID, curMaxSpill, curOut = "", 64<<20, &tools.ToolInvocationOut{}
	_, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "../escape.json"}, tools.WithSaveAs("verify", tool.Run))
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.ScratchExportInvalidDestination {
		t.Fatalf("traversal err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
	}
	if n := countExecutions(); n != 0 {
		t.Fatalf("preflight refusal recorded %d execution(s), want 0", n)
	}

	// 2. Single synchronous verify run exports JSON to scratch while preserving
	// out.SourceRun execution receipt and conservative CustodyMixed (opaque subprocess).
	replayInvID, curMaxSpill, curOut = "", 64<<20, &tools.ToolInvocationOut{}
	raw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify.json"}, tools.WithSaveAs("verify", tool.Run))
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
	if env.Tool != "verify" || env.Saved.Path != "$scratch/verify.json" || !env.Saved.Complete {
		t.Fatalf("unexpected verify saved envelope: %+v", env)
	}
	savedBytes, err := os.ReadFile(filepath.Join(scratchDir, "verify.json"))
	testutil.FailErr(t, "read verify.json", err)
	if !strings.Contains(string(savedBytes), "verify-ok") {
		t.Fatalf("saved verify.json missing stdout: %s", string(savedBytes))
	}
	assess, err := svc.Inspect(hostMetaDir, scratchDir, f.Session, "verify.json")
	testutil.FailErr(t, "inspect verify.json custody", err)
	if !assess.Found || assess.Custody != scratchexport.CustodyMixed || !assess.ExternalUntrusted || assess.ExactMappingValid {
		t.Fatalf("verify.json must bind conservative CustodyMixed + ExternalUntrusted + ExactMappingValid=false: %+v", assess)
	}

	// 3. Same-occurrence replay after removing verify.json returns the recorded
	// bounded response without re-executing verify (persistent count stays 1) or recreating the file.
	testutil.FailErr(t, "remove verify.json", os.Remove(filepath.Join(scratchDir, "verify.json")))
	replayInvID = capturedInvID
	replayed, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify.json"}, tools.WithSaveAs("verify", tool.Run))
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
	// outcome with safe non-rerunning export_error (no raw host paths) and keeps
	// out.SourceRun intact; replaying that occurrence returns the recorded bounded
	// response without re-executing verify (persistent count increments only once).
	execBeforeLate := countExecutions()
	replayInvID, curMaxSpill, curOut = "", 16, &tools.ToolInvocationOut{}
	lateRaw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify-late.json"}, tools.WithSaveAs("verify", tool.Run))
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
		} `json:"export_error"`
	}
	testutil.FailErr(t, "unmarshal verify late failure", json.Unmarshal([]byte(lateRaw), &lateVerifyEnv))
	if !lateVerifyEnv.ExportError.OperationCompleted || lateVerifyEnv.ExportError.RerunOperation || lateVerifyEnv.ExportError.Path != "$scratch/verify-late.json" {
		t.Fatalf("unexpected verify late export_error: %+v", lateVerifyEnv.ExportError)
	}
	if curOut.SourceRun == nil || curOut.SourceRun.Verdict != api.SourceVerdictPassed {
		t.Fatalf("late publication failure lost execution receipt: %+v", curOut.SourceRun)
	}
	if n := countExecutions(); n != execBeforeLate+1 {
		t.Fatalf("late failure run recorded %d executions, want %d", n, execBeforeLate+1)
	}
	// Replay of the late-failed occurrence returns the recorded bounded outcome
	// without re-executing verify.
	replayInvID = capturedInvID
	lateReplayed, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify-late.json"}, tools.WithSaveAs("verify", tool.Run))
	testutil.FailErr(t, "verify late failure replay", err)
	if lateReplayed != lateRaw {
		t.Fatalf("replayed late failure differed:\ngot:  %s\nwant: %s", lateReplayed, lateRaw)
	}
	if n := countExecutions(); n != execBeforeLate+1 {
		t.Fatalf("replay of late-failed verify re-executed producer: count=%d want %d", n, execBeforeLate+1)
	}

	// 5. Background verify response with no durable pending-verify settlement owner
	// (program_attend returns State:"running" without continuing/parking a pending
	// verify binding) must never be published as completed save_as success OR an
	// orphaned save_as_pending promise: it must fail explicitly with export_error
	// and write no scratch file.
	bgTool := &native.VerifyTool{
		Programs:        f.Runtime,
		DeclaredCommand: func(string) string { return "sleep 5 &" },
	}
	replayInvID, curMaxSpill, curOut = "", 64<<20, &tools.ToolInvocationOut{}
	bgRaw, err := f.Invoke(t, t.Context(), "verify", map[string]any{"save_as": "verify-bg.json"}, tools.WithSaveAs("verify", bgTool.Run))
	testutil.FailErr(t, "background verify save_as", err)
	var bgEnv struct {
		ProgramID     string `json:"program_id"`
		SaveAsPending *struct {
			Path   string `json:"path"`
			Status string `json:"status"`
			Handle string `json:"handle"`
		} `json:"save_as_pending"`
		ExportError *struct {
			Code               string `json:"code"`
			OperationCompleted bool   `json:"operation_completed"`
			RerunOperation     bool   `json:"rerun_operation"`
		} `json:"export_error"`
		Saved *scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal bg verify response", json.Unmarshal([]byte(bgRaw), &bgEnv))
	if bgEnv.Saved != nil {
		t.Fatalf("background verify must NEVER publish start receipt as completed save_as success: %s", bgRaw)
	}
	if bgEnv.SaveAsPending != nil {
		t.Fatalf("background verify without durable settlement owner must NOT emit orphaned save_as_pending: %s", bgRaw)
	}
	if bgEnv.ExportError == nil || bgEnv.ExportError.Code != "SCRATCH_EXPORT_OUTCOME_PERSISTENCE_FAILED" || bgEnv.ExportError.OperationCompleted || bgEnv.ExportError.RerunOperation {
		t.Fatalf("expected explicit non-completed export_error for unowned pending verify, got: %s", bgRaw)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "verify-bg.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("background/parked verify must not write scratch file before settlement: %v", statErr)
	}
}

func TestUnsettledVerifyLifecycleDistinguishesHandlesAndSettledState(t *testing.T) {
	t.Parallel()

	// 1. RunningProgramResult top-level handle is retained ahead of ProgramID.
	rawRunning := `{"program_id":"prog-99","state":"running","handle":"job-handle-42"}`
	unsettled, handle := native.UnsettledVerifyLifecycle(rawRunning, tools.ToolContext{
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{
			CommandProgram: &api.CommandProgramReceipt{ID: "prog-99", State: "running"},
		}},
	})
	if !unsettled || handle != "job-handle-42" {
		t.Fatalf("RunningProgramResult: got unsettled=%v handle=%q, want true job-handle-42", unsettled, handle)
	}

	// 2. Authoritative Completion.ResultHandle wins even when raw payload is not valid ProgramOutcome JSON.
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
	// must not remain pending indefinitely.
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

	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), fixedMetaOutcomes(dataDir))

	var authAllowed atomic.Bool
	authAllowed.Store(true)

	parking := &testVerifyParking{}
	f.Runtime.Parking = parking
	f.Runtime.ParkThreshold = 15 * time.Millisecond
	f.Runtime.PendingVerify.Service = svc
	f.Runtime.PendingVerify.SessionDirs = func(_ context.Context, sessionID string) (string, string, bool, error) {
		if sessionID == f.Session {
			return scratchDir, metaDir, true, nil
		}
		return "", "", false, nil
	}
	f.Runtime.PendingVerify.AuthorizeWrite = func(_ context.Context, sessionID string, _ scratch.Destination) error {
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
			tc.Host.AuthorizeScratchWrite = func(_ context.Context, _ scratch.Destination) error {
				if !authAllowed.Load() {
					return scratchexport.ErrWriteNotAuthorized
				}
				return nil
			}
			return tools.WithSaveAs("verify", verifyTool.Run)(runCtx, callArgs, tc)
		})
		return out, capturedInvID, err
	}
	invokeVerify := func(args map[string]any) (string, string, error) {
		return invokeVerifyWithMeta(args, metaDir)
	}

	// 1. Normal VerifyTool.Run parks past ParkThreshold, persists genuinely
	// authorized pending metadata before relinquishing control (without duplicating
	// raw verify command/args), publishes once on settleParked, and preserves
	// the exact first bounded response across duplicate ReceiptResult and restart.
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
	// Verify pending-verify metadata does not duplicate raw verify commands/arguments.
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
	if !strings.Contains(settled1, `"$scratch/verify-parked.json"`) || !strings.Contains(settled1, `"complete":true`) {
		t.Fatalf("parked verify settlement missing saved receipt: %s", settled1)
	}
	savedRaw, err := os.ReadFile(filepath.Join(scratchDir, "verify-parked.json"))
	testutil.FailErr(t, "read verify-parked.json", err)
	if !strings.Contains(string(savedRaw), cmdSentinel) {
		t.Fatalf("verify-parked.json missing command output: %s", string(savedRaw))
	}
	assess1, err := svc.Inspect(metaDir, scratchDir, f.Session, "verify-parked.json")
	testutil.FailErr(t, "Inspect verify-parked.json", err)
	if !assess1.Found || !assess1.ExternalUntrusted || assess1.ExactMappingValid {
		t.Fatalf("unexpected verify custody: %+v", assess1)
	}

	// Duplicate ReceiptResult calls against the genuinely persisted pending record
	// must return the exact first bounded response (not a bare program result).
	receiptOut1, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDoc.ProgramID)
	testutil.FailErr(t, "ReceiptResult 1 on parked verify", err)
	receiptOut2, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDoc.ProgramID)
	testutil.FailErr(t, "ReceiptResult 2 on parked verify", err)
	if receiptOut1 != settled1 || receiptOut2 != settled1 {
		t.Fatalf("duplicate ReceiptResult lost first bounded response:\nsettled: %s\nrec1:    %s\nrec2:    %s", settled1, receiptOut1, receiptOut2)
	}

	// Losing write permission later does not undo a save, so the reply stays.
	authAllowed.Store(false)
	revokedOut, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDoc.ProgramID)
	testutil.FailErr(t, "ReceiptResult with revoked authority", err)
	if revokedOut != settled1 {
		t.Fatalf("a saved check is reported differently once writing is refused: %s", revokedOut)
	}
	authAllowed.Store(true)

	// Restart replay through fresh file outcomes returns the exact settled response.
	freshSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), fixedMetaOutcomes(dataDir))
	_, replayed1, found1, err := freshSvc.LookupReplay(ctx, f.Session, invID1, scratchDir, metaDir, "verify-parked.json", func(context.Context, scratch.Destination) error { return nil })
	testutil.FailErr(t, "restart LookupReplay parked verify", err)
	if !found1 || !replayed1.Succeeded || replayed1.ResponseBody != settled1 {
		t.Fatalf("restart replay mismatch: found=%v out=%+v", found1, replayed1)
	}

	// 2. Late publication failure on parked verify settlement surfaces visibly
	// alongside the completed operation outcome and stays preserved across
	// duplicate ReceiptResult calls.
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
	// Create collision after verify parked, before it completes.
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
	// Duplicate ReceiptResult preserves the exact late export_error response.
	dupCollisionOut, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDoc2.ProgramID)
	testutil.FailErr(t, "duplicate ReceiptResult after late collision", err)
	if dupCollisionOut != settled2 {
		t.Fatalf("duplicate ReceiptResult lost late export_error:\ngot:  %s\nwant: %s", dupCollisionOut, settled2)
	}

	// 3. Different valid destination with the same session/program/invocation IDs
	// in the persisted pending record must fail closed against invocation_receipts.args_digest.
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

	// 4. Mismatched occurrence identity in persisted pending record fails closed.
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

	// 5. Previously denied settlement cannot become a later successful write
	// even if write policy is subsequently re-enabled.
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
	// Now re-enable policy: ReceiptResult must replay the recorded denial and must not write.
	authAllowed.Store(true)
	replayedDenied, err := f.Runtime.ReceiptResult(ctx, f.Session, parkedDeniedDoc.ProgramID)
	testutil.FailErr(t, "ReceiptResult after policy re-enabled", err)
	if !strings.Contains(replayedDenied, `"SCRATCH_EXPORT_WRITE_DENIED"`) || strings.Contains(replayedDenied, `"saved"`) {
		t.Fatalf("previously denied settlement became a successful write after policy change: %s", replayedDenied)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "verify-denied-terminal.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("denied settlement wrote scratch file after policy change: %v", statErr)
	}

	// 6. Interrupted persistence of pending record before relinquishing control:
	// reports actual parked state + export_error with operation_completed=false,
	// no save_as_pending promise, and no raw host paths.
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

// A verify that continues in the background settles its save_as when the
// job ends, whether the export lands or the destination was taken meanwhile;
// command_output carries no result while the job runs and the same settled
// result on every later read.
func TestVerifyBackgroundSaveAsSettlementReachesCommandOutput(t *testing.T) {
	for _, occupied := range []bool{false, true} {
		t.Run(map[bool]string{false: "destination free", true: "destination taken while running"}[occupied], func(t *testing.T) {
			assertBackgroundVerifySettlement(t, occupied)
		})
	}
}

func assertBackgroundVerifySettlement(t *testing.T, occupyWhileRunning bool) {
	ctx := t.Context()
	f := programtest.New(t, programtest.Options{})
	bgClock := programtest.NewManualClock()
	f.Runtime.Clock = bgClock
	f.Runtime.Parking = nil
	f.Runtime.ParkThreshold = 0

	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), fixedMetaOutcomes(t.TempDir()))
	f.Runtime.PendingVerify.Service = exportSvc
	f.Runtime.PendingVerify.SessionDirs = func(_ context.Context, sessionID string) (string, string, bool, error) {
		if sessionID == f.Session {
			return scratchDir, metaDir, true, nil
		}
		return "", "", false, nil
	}
	f.Runtime.PendingVerify.AuthorizeWrite = func(context.Context, string, scratch.Destination) error { return nil }

	verifyTool := &native.VerifyTool{Programs: f.Runtime}
	testutil.FailErr(t, "register verify", f.Runtime.Registry.Register("verify", verifyTool.Run))

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseProgram := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseProgram)
	f.Runtime.Evaluate = func(evalCtx context.Context, _ commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		close(entered)
		select {
		case <-release:
			_, _ = fmt.Fprint(ports.Streams.Output, "verify-bg-ok\n")
			return commandprogram.ProgramOutcome{}, nil
		case <-evalCtx.Done():
			return commandprogram.ProgramOutcome{Status: 130}, evalCtx.Err()
		}
	}

	type bgStartRes struct {
		raw string
		err error
	}
	bgCh := make(chan bgStartRes, 1)
	go func() {
		raw, runErr := f.Invoke(t, ctx, "verify", map[string]any{
			"command": "echo verify-bg-ok",
			"save_as": "verify-bg.json",
		}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			tc.Host.SessionScratchDir = scratchDir
			tc.Host.SessionScratchExportMetaDir = metaDir
			tc.Host.ScratchExport = exportSvc
			tc.Host.AuthorizeScratchWrite = func(context.Context, scratch.Destination) error { return nil }
			return f.Runtime.Executor.Invoke(runCtx, "verify", args, tc)
		})
		bgCh <- bgStartRes{raw: raw, err: runErr}
	}()

	// attend arms the inline-wait timer on bgClock before spawning Evaluate, so
	// receiving entered guarantees the program is running and the timer is armed.
	select {
	case <-entered:
	case early := <-bgCh:
		t.Fatalf("verify exited before background continuation: err=%v raw=%s", early.err, early.raw)
	}
	bgClock.Advance(toolcontract.ProgramInlineWait + time.Millisecond)
	bgStart := <-bgCh
	testutil.FailErr(t, "VerifyTool.Run backgrounded", bgStart.err)
	var bgDoc command.RunningProgramResult
	testutil.FailErr(t, "unmarshal backgrounded verify", json.Unmarshal([]byte(bgStart.raw), &bgDoc))
	if bgDoc.Handle == "" || !strings.Contains(bgStart.raw, `"save_as_pending"`) {
		t.Fatalf("expected a pending background save_as, got: %s", bgStart.raw)
	}

	outputTool := &command.CommandOutputTool{Registry: f.Runtime.Supervisor.Background}
	outputTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: f.Session, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	jobOutputArgs := map[string]any{"handle": bgDoc.Handle, "cursor": "0"}
	type saveAsResult struct {
		Saved       *scratchexport.SavedSummary `json:"saved"`
		ExportError *struct {
			Code string `json:"code"`
		} `json:"export_error"`
	}
	type jobOutputData struct {
		Running      bool          `json:"running"`
		SaveAsResult *saveAsResult `json:"save_as_result"`
	}
	read := func(label string) jobOutputData {
		t.Helper()
		raw, err := outputTool.Run(ctx, jobOutputArgs, outputTC)
		testutil.FailErr(t, label, err)
		var data jobOutputData
		testutil.FailErr(t, "unmarshal "+label, json.Unmarshal([]byte(raw), &data))
		return data
	}

	if running := read("command_output while running"); !running.Running || running.SaveAsResult != nil {
		t.Fatalf("running job must report no save_as result: %+v", running)
	}
	destPath := filepath.Join(scratchDir, "verify-bg.json")
	if occupyWhileRunning {
		testutil.FailErr(t, "occupy destination", os.WriteFile(destPath, []byte("occupant"), 0o600))
	}

	// Release the program and wait for the background lifecycle to settle.
	releaseProgram()
	_, _, waitErr := f.Runtime.Supervisor.Background.Lifecycle.Wait(ctx, f.Session, bgDoc.Handle)
	testutil.FailErr(t, "wait for background verify", waitErr)

	first, second := read("first settled read"), read("second settled read")
	if first.Running || first.SaveAsResult == nil || !reflect.DeepEqual(first.SaveAsResult, second.SaveAsResult) {
		t.Fatalf("settled save_as result missing or unstable:\nfirst:  %+v\nsecond: %+v", first.SaveAsResult, second.SaveAsResult)
	}
	saved, err := os.ReadFile(destPath)
	testutil.FailErr(t, "read destination", err)
	if occupyWhileRunning {
		if first.SaveAsResult.Saved != nil || first.SaveAsResult.ExportError == nil ||
			first.SaveAsResult.ExportError.Code != scratchexport.ErrorCode(scratchexport.ErrDestinationExists).String() || string(saved) != "occupant" {
			t.Fatalf("taken destination: result %+v, destination %q", first.SaveAsResult, saved)
		}
		return
	}
	if first.SaveAsResult.Saved == nil || first.SaveAsResult.Saved.RelPath != "verify-bg.json" || !first.SaveAsResult.Saved.Complete ||
		!json.Valid(saved) || !strings.Contains(string(saved), "verify-bg-ok") {
		t.Fatalf("free destination: result %+v, destination %s", first.SaveAsResult, saved)
	}
}

func TestVerifyPendingRestartPreservesConfiguredSpillCeiling(t *testing.T) {
	ctx := t.Context()
	f := programtest.New(t, programtest.Options{})
	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), fixedMetaOutcomes(t.TempDir()))
	f.Runtime.PendingVerify.Service = exportSvc
	f.Runtime.PendingVerify.SessionDirs = func(_ context.Context, sessionID string) (string, string, bool, error) {
		if sessionID == f.Session {
			return scratchDir, metaDir, true, nil
		}
		return "", "", false, nil
	}
	f.Runtime.PendingVerify.AuthorizeWrite = func(context.Context, string, scratch.Destination) error { return nil }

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
	// binding with a small configured spill ceiling (128 bytes) and settle via
	// SettleByProgramID (simulating restart with no in-memory state).
	args := map[string]any{"command": "echo big-verify-output", "save_as": "verify-small-cap.json"}
	rec := beginVerifyReceipt("asst-small-cap", "call-small-cap", args)

	coord := scratchexport.PendingVerifyCoordinator{
		Service:        exportSvc,
		OriginLookup:   invocation.NewReceiptOriginReader(f.Database),
		SessionDirs:    f.Runtime.PendingVerify.SessionDirs,
		AuthorizeWrite: f.Runtime.PendingVerify.AuthorizeWrite,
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
	// must refuse atomically with SCRATCH_EXPORT_RECORD_TOO_LARGE without publishing any scratch file.
	oversizedSettled := `{"program_id":"prog-small-cap","state":"completed","status":0,"stdout":"` + strings.Repeat("v", 256) + `","truncated":false}`
	settledOut := coord.SettleByProgramID(ctx, f.Session, "prog-small-cap", rec.ID, command.ReadSettledCheck(oversizedSettled))
	if !strings.Contains(settledOut, `"export_error"`) || !strings.Contains(settledOut, `"SCRATCH_EXPORT_RECORD_TOO_LARGE"`) || !strings.Contains(settledOut, `"operation_completed":true`) {
		t.Fatalf("oversized verify envelope across restart did not fail atomically with SCRATCH_EXPORT_RECORD_TOO_LARGE: %s", settledOut)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, "verify-small-cap.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("oversized verify envelope published a scratch file despite configured 128-byte ceiling: %v", statErr)
	}

	// Normal ceiling complete envelope across restart: verify complete=true on
	// both initial settlement and replay.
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
	firstOut := coord.SettleByProgramID(ctx, f.Session, "prog-complete-cap", recOK.ID, command.ReadSettledCheck(completeSettled))
	replayOut := coord.SettleByProgramID(ctx, f.Session, "prog-complete-cap", recOK.ID, command.ReadSettledCheck(completeSettled))
	var firstEnv, replayEnv struct {
		Saved *struct {
			Path     string `json:"path"`
			Complete bool   `json:"complete"`
		} `json:"saved"`
	}
	testutil.FailErr(t, "decode first settled envelope", json.Unmarshal([]byte(firstOut), &firstEnv))
	testutil.FailErr(t, "decode replay settled envelope", json.Unmarshal([]byte(replayOut), &replayEnv))
	if firstEnv.Saved == nil || !firstEnv.Saved.Complete || firstEnv.Saved.Path != "$scratch/verify-complete-cap.json" {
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

func TestVerifyRefusedParkWithFailedPersistFallsBackToContinueProgramExportError(t *testing.T) {
	ctx := t.Context()
	runCase := func(t *testing.T, name string, permanentBlock bool, dest string) {
		t.Helper()
		f := programtest.New(t, programtest.Options{})
		bgClock := programtest.NewManualClock()
		scratchDir := t.TempDir()
		metaDir := t.TempDir()
		blockerPath := filepath.Join(metaDir, "pending-verify")
		// Block pending-verify before the first parkProgram attempt in both cases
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

		exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), fixedMetaOutcomes(t.TempDir()))
		f.Runtime.PendingVerify.Service = exportSvc
		f.Runtime.PendingVerify.SessionDirs = func(_ context.Context, sessionID string) (string, string, bool, error) {
			if sessionID == f.Session {
				return scratchDir, metaDir, true, nil
			}
			return "", "", false, nil
		}
		f.Runtime.PendingVerify.AuthorizeWrite = func(context.Context, string, scratch.Destination) error { return nil }

		verifyTool := &native.VerifyTool{Programs: f.Runtime}
		testutil.FailErr(t, "register verify", f.Runtime.Registry.Register("verify", verifyTool.Run))

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseProgram := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseProgram)
		f.Runtime.Evaluate = func(evalCtx context.Context, _ commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
			close(entered)
			select {
			case <-release:
				_, _ = fmt.Fprintf(ports.Streams.Output, "%s-ok\n", name)
				return commandprogram.ProgramOutcome{}, nil
			case <-evalCtx.Done():
				return commandprogram.ProgramOutcome{Status: 130}, evalCtx.Err()
			}
		}

		type runRes struct {
			raw string
			err error
		}
		resCh := make(chan runRes, 1)
		go func() {
			raw, err := f.Invoke(t, ctx, "verify", map[string]any{
				"command":        "echo " + name + "-ok",
				"save_as":        dest,
				"until_complete": true,
			}, func(runCtx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				tc.Host.SessionScratchDir = scratchDir
				tc.Host.SessionScratchExportMetaDir = metaDir
				tc.Host.ScratchExport = exportSvc
				tc.Host.AuthorizeScratchWrite = func(context.Context, scratch.Destination) error { return nil }
				return f.Runtime.Executor.Invoke(runCtx, "verify", args, tc)
			})
			resCh <- runRes{raw: raw, err: err}
		}()

		select {
		case <-entered:
		case early := <-resCh:
			t.Fatalf("%s: verify exited before starting command: raw=%s err=%v", name, early.raw, early.err)
		}

		// Advance past ProgramInlineWait so attend enters the until_complete park
		// path, observes ParkProgram refusal, and falls through to continueProgram.
		bgClock.Advance(toolcontract.ProgramInlineWait + time.Second)
		testutil.Receive(t, name+" ParkProgram invocation", parker.called)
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

		// Release program and await actual background job settlement before checking
		// publication state on disk.
		releaseProgram()
		_, _, waitErr := f.Runtime.Supervisor.Background.Lifecycle.Wait(ctx, f.Session, running.Handle)
		testutil.FailErr(t, name+" wait for background verify", waitErr)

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

func fixedMetaOutcomes(dir string) scratchexport.FileOutcomes {
	return scratchexport.FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return dir, nil }}
}

func TestUnsettledVerifyLifecycleFailsClosedOnUnknownInFlightState(t *testing.T) {
	t.Parallel()

	// Terminal states settle cleanly.
	for _, terminal := range api.CommandProgramStateTerminalValues() {
		raw := `{"program_id":"p1","state":"` + string(terminal) + `"}`
		if unsettled, _ := native.UnsettledVerifyLifecycle(raw, tools.ToolContext{}); unsettled {
			t.Errorf("terminal state %q reported unsettled", terminal)
		}
	}

	// Known unsettled and unknown non-empty states must fail closed as unsettled
	// so an unknown in-flight state is never published as complete.
	for _, state := range []string{"parked", "held", "running", "background", "pending", "awaiting_approval", "future_inflight"} {
		raw := `{"program_id":"p2","state":"` + state + `"}`
		unsettled, handle := native.UnsettledVerifyLifecycle(raw, tools.ToolContext{})
		if !unsettled || handle != "p2" {
			t.Errorf("state %q: UnsettledVerifyLifecycle = (%v, %q), want (true, p2)", state, unsettled, handle)
		}
	}

	// Terminal parent with surviving BackgroundJobs must not remain unsettled
	// (no durable pending-verify owner exists for a terminal parent).
	for _, terminal := range api.CommandProgramStateTerminalValues() {
		raw := `{"program_id":"p3","state":"` + string(terminal) + `","background_jobs":[{"handle":"bg-surviving-1"}]}`
		if unsettled, handle := native.UnsettledVerifyLifecycle(raw, tools.ToolContext{}); unsettled || handle != "" {
			t.Errorf("terminal state %q with surviving background_jobs: got (%v, %q), want (false, \"\")", terminal, unsettled, handle)
		}
	}
}
