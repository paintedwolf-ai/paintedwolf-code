package session_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/session/protection"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// admittedDirectIPLaunch binds the fixture's actual action lease and carries its
// live recheck as the agent launch's current authority, as tool producers do.
func admittedDirectIPLaunch(t *testing.T, subject, sessionID, callID, dir string) exec.LaunchPlan {
	t.Helper()
	boundary := &confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDirectIP}
	identity := confine.EgressCommand{SessionID: sessionID, ToolCallID: callID, ProjectDir: dir}
	lease, err := confine.BindAction(boundary, identity)
	testutil.FailErr(t, "admit direct-ip action", err)
	t.Cleanup(func() { lease.Close(context.Background()) })
	plan := exec.AgentLaunch(exec.LaunchAgentCommand, subject, boundary)
	plan.CurrentAuthority = func(ctx context.Context) error { return lease.ValidateLaunch(ctx, boundary, identity) }
	return plan
}

func TestBuildProtectionStateNamesTheActiveDirectJob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep-based fixture is unix-oriented")
	}
	reg := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 4}, bgprocess.Hooks{})
	runner := hostcmd.NewRunner()
	dir := t.TempDir()
	handle, err := reg.StartPipeline(context.Background(), bgprocess.PipelineSpec{
		SessionID: "sess-prot", ProjectID: "proj",
		Request: hostcmd.Request{
			ProjectDir: dir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
			Launch:     admittedDirectIPLaunch(t, "protection test", "sess-prot", "call-direct-1", dir),
		},
		Runner:     runner,
		Mode:       bgprocess.JobModeBackground,
		ToolCallID: "call-direct-1",
	})
	testutil.FailErr(t, "start", err)
	t.Cleanup(func() {
		_, _ = reg.Lifecycle.Stop("sess-prot", handle, bgprocess.TerminationStoppedByAgent)
		if _, _, err := reg.Lifecycle.Wait(context.Background(), "sess-prot", handle); err != nil {
			t.Errorf("wait for background command: %v", err)
		}
	})

	prot := protection.BuildProtectionState("sess-prot", reg)
	if prot == nil || len(prot.BackgroundDirect) != 1 {
		t.Fatalf("prot = %+v", prot)
	}
	if prot.BackgroundDirect[0].Status != api.SessionBackgroundDirectStatusActive {
		t.Fatalf("status = %s", prot.BackgroundDirect[0].Status)
	}
	if prot.BackgroundDirect[0].ToolCallID != "call-direct-1" {
		t.Fatalf("tool_call_id = %q", prot.BackgroundDirect[0].ToolCallID)
	}

	unknownProt := protection.BuildProtectionState("sess-unknown", unknownDirectIPJobsStub{})
	if unknownProt == nil || len(unknownProt.BackgroundDirect) != 1 {
		t.Fatalf("unknown liveness prot = %+v", unknownProt)
	}
	if unknownProt.BackgroundDirect[0].Status != api.SessionBackgroundDirectStatusUnknown {
		t.Fatalf("unknown liveness status = %q, want %q", unknownProt.BackgroundDirect[0].Status, api.SessionBackgroundDirectStatusUnknown)
	}
	if unknownProt.BackgroundDirect[0].ProcessID != "h-unknown" || unknownProt.BackgroundDirect[0].ToolCallID != "call-unknown" {
		t.Fatalf("unknown liveness job = %+v", unknownProt.BackgroundDirect[0])
	}
}

type unknownDirectIPJobsStub struct{}

func (unknownDirectIPJobsStub) ActiveExecutionJobs(string) []bgprocess.ActiveExecutionJob {
	return nil
}

func (unknownDirectIPJobsStub) ActiveDirectIPJobs(string) []bgprocess.ActiveDirectIPJob {
	return []bgprocess.ActiveDirectIPJob{{
		Handle:     "h-unknown",
		ToolCallID: "call-unknown",
		Status:     api.JobLivenessUnknown,
	}}
}

func TestProtectionStateReconstructEmitsOnceWithoutDestinations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep-based fixture is unix-oriented")
	}
	reg := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 4}, bgprocess.Hooks{})
	runner := hostcmd.NewRunner()
	dir := t.TempDir()
	handle, err := reg.StartPipeline(context.Background(), bgprocess.PipelineSpec{
		SessionID: "sess-rec", ProjectID: "proj",
		Request: hostcmd.Request{
			ProjectDir: dir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
			Launch:     admittedDirectIPLaunch(t, "reconstruct test", "sess-rec", "call-9", dir),
		},
		Runner: runner,
		Mode:   bgprocess.JobModeBackground, ToolCallID: "call-9",
	})
	testutil.FailErr(t, "start", err)
	t.Cleanup(func() {
		_, _ = reg.Lifecycle.Stop("sess-rec", handle, bgprocess.TerminationStoppedByAgent)
		if _, _, err := reg.Lifecycle.Wait(context.Background(), "sess-rec", handle); err != nil {
			t.Errorf("wait for background command: %v", err)
		}
	})

	mgr := session.NewHost(storetest.New(t, testdbseed.DefaultProjectID), session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetBackgroundRegistry(reg)
	var emits atomic.Int32
	mgr.Chats.Protection.SetDirectIPReconstructHook(func(sessionID, gotHandle, toolCallID string) {
		emits.Add(1)
		if sessionID != "sess-rec" || gotHandle != handle || toolCallID != "call-9" {
			t.Errorf("unexpected reconstruct args: %s %s %s", sessionID, gotHandle, toolCallID)
		}
	})

	_ = mgr.Chats.Protection.ProtectionStateForSession("sess-rec")
	_ = mgr.Chats.Protection.ProtectionStateForSession("sess-rec")
	if got := emits.Load(); got != 1 {
		t.Fatalf("reconstruct emits = %d want 1", got)
	}

	var replacementEmits atomic.Int32
	mgr.Chats.Protection.SetDirectIPReconstructHook(func(_, _, _ string) {
		replacementEmits.Add(1)
	})
	_ = mgr.Chats.Protection.ProtectionStateForSession("sess-rec")
	if got := replacementEmits.Load(); got != 1 {
		t.Fatalf("replacement hook emits = %d want 1", got)
	}
}

func TestRevokeChatGrantAfterRecoveryKeepsBackgroundWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep-based fixture is unix-oriented")
	}
	reg := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 4}, bgprocess.Hooks{})
	runner := hostcmd.NewRunner()
	dir := t.TempDir()
	handle, err := reg.StartPipeline(context.Background(), bgprocess.PipelineSpec{
		SessionID: "sess-rev", ProjectID: "proj",
		Request: hostcmd.Request{
			ProjectDir: dir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
			Launch:     admittedDirectIPLaunch(t, "revocation test", "sess-rev", "call-rev", dir),
		},
		Runner: runner,
		Mode:   bgprocess.JobModeBackground,
	})
	testutil.FailErr(t, "start", err)
	t.Cleanup(func() {
		_, _ = reg.Lifecycle.Stop("sess-rev", handle, bgprocess.TerminationStoppedByAgent)
		if _, _, err := reg.Lifecycle.Wait(context.Background(), "sess-rev", handle); err != nil {
			t.Errorf("wait for background command: %v", err)
		}
	})

	store := settings.NewMemoryCapabilityGrantStore()
	rt := approvalstate.NewSocketCapabilityRuntime(store)
	t.Cleanup(rt.Close)
	approved, resolved := tempSocket(t)
	grant := confine.SocketGrant{ApprovedPath: approved, ResolvedPath: resolved}
	if socketref.Platform().Command == socketref.RetainedObject {
		owner, err := socketref.Capture(approved)
		testutil.FailErr(t, "capture actual socket authority", err)
		t.Cleanup(func() { owner.Close() })
		grant.Binding = owner.Binding()
	}
	target := hitl.ApprovalSocketTarget{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding}
	if created, err := store.ApplyGrant(hitl.ApprovalGrant{
		ID:               "grant_t",
		Scope:            hitl.ApprovalGrantScopeChat,
		ChatSessionID:    "sess-rev",
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: grant.ApprovedPath, Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{target}}},
		ApprovedPath:     grant.ApprovedPath,
		ResolvedPath:     grant.ResolvedPath,
		Binding:          grant.Binding,
		OwnerOperationID: "cp",
	}); err != nil || !created {
		t.Fatalf("actual socket grant was not installed: created=%v err=%v", created, err)
	}
	if len(rt.AppliedGrants("sess-rev")) != 1 {
		t.Fatal("expected live chat grant")
	}
	if ok, err := store.RevokeGrant("grant_t"); err != nil || !ok {
		t.Fatalf("revoke found no grant: ok=%v err=%v", ok, err)
	}
	if len(rt.AppliedGrants("sess-rev")) != 0 {
		t.Fatal("revoke must affect next boundary")
	}
	prot := protection.BuildProtectionState("sess-rev", reg)
	if prot == nil || len(prot.BackgroundDirect) != 1 {
		t.Fatalf("still-running direct process must keep warning, prot=%+v", prot)
	}
}

func TestProtectionStateReportsStartupOverrides(t *testing.T) {
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "off")
	root := t.TempDir()
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", root)
	prot := protection.BuildProtectionState("session", nil)
	if prot == nil || !prot.ControlPlaneReadsAllowed || len(prot.AdditionalWriteRoots) != 1 {
		t.Fatalf("startup overrides = %+v", prot)
	}
	if prot.SandboxBypass {
		t.Fatal("partial overrides reported as full bypass")
	}
	if len(confine.SecretReadDenyRoots()) != 0 {
		t.Fatal("read override disagrees with enforced read roots")
	}
}

// tempSocket listens on a short unix socket path and returns its approved and resolved paths.
func tempSocket(t *testing.T) (approved, resolved string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "sk") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen unix", err)
	t.Cleanup(func() { _ = ln.Close() })
	resolved, err = filepath.EvalSymlinks(path)
	testutil.FailErr(t, "eval symlinks", err)
	return path, resolved
}

func TestTaskScopeCapExceeded(t *testing.T) {
	caps := workeradmission.ParallelTaskCaps{MaxRead: spawn.DefaultMaxReadTaskWorkers, MaxWrite: spawn.DefaultMaxWriteTaskWorkers}
	active := make([]api.WorkerTask, caps.MaxWrite)
	for i := range active {
		active[i] = api.WorkerTask{Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"pkg/a.go"}}}
	}
	if !workeradmission.TaskScopeCapExceeded(active, api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"pkg/b.go"}}, caps) {
		t.Fatal("expected write cap exceeded")
	}
}

// Overlay diffs retain their source generation in completion proof.
func TestOverlayChangedPathsFeedWorkerProof(t *testing.T) {
	dir := t.TempDir()
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"space_pacifism/main.py"}}
	baseline := testbaseline.Capture(t, "root", dir)
	testbaseline.RecordBranch(t, "root", dir, dir)
	if err := os.MkdirAll(filepath.Join(dir, "space_pacifism"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "space_pacifism/main.py"), []byte("new\n"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	task := &api.WorkerTask{
		AgentType: "implementer",
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: dir,
		WorkerFolders: testbaseline.BranchWithBaseline(t, dir, baseline), // claimed branch (test uses same tree)
		Scope:         &scope,
	}
	changed, err := session.InspectOverlayChangedEntries(t.Context(), task, nil, "")
	testutil.FailErr(t, "inspect worker entries", err)
	proof, err := workercompletion.BuildWorkerCompletionProofWithEntries(t.Context(), nil, nil, changed, scope.Paths, workercompletion.SourceRevision{
		Revision: "revision-1", RootDigest: "root-1",
	})
	testutil.FailErr(t, "build worker proof", err)
	if len(proof.ChangedPaths) != 1 || proof.ChangedPaths[0] != "space_pacifism/main.py" {
		t.Fatalf("ChangedPaths = %v, want [space_pacifism/main.py]", proof.ChangedPaths)
	}
	if proof.SourceRevision != "revision-1" || proof.SourceRootDigest != "root-1" {
		t.Fatalf("source generation = %q/%q", proof.SourceRevision, proof.SourceRootDigest)
	}
}

func TestFormatWorkerCompletionEnvelopeIncludesProofAndReportJSON(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:   "job-1",
		State:   "complete",
		Summary: "done",
		Body:    "done",
		Proof: workercompletion.WorkerCompletionProof{
			ChangedPaths: []string{"src/a.go"},
			ReceiptCount: 2,
		},
		Report: workercompletion.WorkerCompletionReport{
			LegStatus:     "complete",
			FilesModified: []string{"src/a.go"},
			ObjectivesMet: []string{"added handler"},
			Brief:         "done",
		},
	})
	if strings.Contains(out, "<digest>") {
		t.Fatalf("unexpected <digest>: %q", out)
	}
	if strings.Contains(out, "<task_result>") {
		t.Fatalf("task_result must be omitted when it equals summary: %q", out)
	}
	if !strings.Contains(out, "<proof_json>") || !strings.Contains(out, "src/a.go") {
		t.Fatalf("missing proof_json: %q", out)
	}
	if !strings.Contains(out, "<report_json>") || !strings.Contains(out, "objectives_met") {
		t.Fatalf("missing report_json: %q", out)
	}
}

func TestWorkerFinalizationSuspendsDespiteBlockedCompletion(t *testing.T) {
	resolver := &stubSummaryResolver{msgs: append(scoutSurveyFixtureMessages(), completeLegToolRow(map[string]any{
		"leg_status": "blocked", "brief": "Parser blocked writes; decision requested.",
	}))}
	decisionChecks := 0
	opts := finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{
		DecisionPending: func(context.Context, string) (bool, error) { decisionChecks++; return true, nil },
	})
	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForChild(t.Context(), resolver, resolver, "child", "implementer", opts)
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	t.Logf("status=%s provenance=%s pending-decision checks=%d", out.Status, out.Provenance, decisionChecks)
	if out.Status != "needs_decision" || decisionChecks == 0 {
		t.Fatalf("unexpected result: %+v checks=%d", out, decisionChecks)
	}
}

func TestDecisionAppearingDuringFinalizationTakesPrecedence(t *testing.T) {
	resolver := &stubSummaryResolver{msgs: scoutSurveyFixtureMessages()}
	checks := 0
	opts := finalizeOpts(resolver, "child", workercloseout.WorkerSummaryFinalizeOpts{
		DecisionPending: func(context.Context, string) (bool, error) { checks++; return checks > 1, nil },
	})
	out, workerEvalErr := workercloseout.FinalizeWorkerSummaryForChild(t.Context(), resolver, resolver, "child", "implementer", opts)
	testutil.FailErr(t, "evaluate worker completion", workerEvalErr)
	if out.Status != "needs_decision" || resolver.prompts != 0 || checks != 2 {
		t.Fatalf("status=%s prompts=%d", out.Status, resolver.prompts)
	}
}

type failedFinalizationLedger struct{ err error }

func (r failedFinalizationLedger) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return evidence.Ledger{}, r.err
}

type failedFinalizationDelivery struct{ err error }

func (r failedFinalizationDelivery) Get(context.Context, string) (workerdeliveries.Delivery, bool, error) {
	return workerdeliveries.Delivery{}, false, r.err
}

type failedFinalizationTranscript struct {
	*stubSummaryResolver
	err error
}

func (r failedFinalizationTranscript) GetWorkerJobMessages(context.Context, string, string) ([]api.Message, error) {
	return nil, r.err
}

func TestWorkerFinalizationStorageFailureDoesNotBecomeCompletion(t *testing.T) {
	// A stopped round without a delivery reads neither the ledger nor the
	// transcript, so only the read of its delivery can fail.
	for _, tc := range []struct {
		failureAt string
		canceled  bool
	}{{"ledger", false}, {"transcript", false}, {"delivery", false}, {"delivery", true}} {
		failureAt, canceled := tc.failureAt, tc.canceled
		t.Run(failureAt+map[bool]string{false: "/normal", true: "/canceled"}[canceled], func(t *testing.T) {
			failure := errors.New("worker storage read failed")
			base := &stubSummaryResolver{msgs: []api.Message{completeLegToolRow(map[string]any{
				"leg_status": "complete", "brief": "The assignment is complete",
			})}}
			base.msgs[0].ToolResult.WorkerReport = nil
			opts := finalizeOpts(base, "child", workercloseout.WorkerSummaryFinalizeOpts{})
			var resolver workercloseout.WorkerSummaryResolver = base
			switch failureAt {
			case "ledger":
				opts.Ledger = failedFinalizationLedger{err: failure}
			case "transcript":
				resolver = failedFinalizationTranscript{stubSummaryResolver: base, err: failure}
			case "delivery":
				opts.Deliveries = failedFinalizationDelivery{err: failure}
			}
			var result workercloseout.WorkerSummaryOutcome
			var err error
			if canceled {
				result, err = workercloseout.FinalizeWorkerSummaryForCanceled(t.Context(), resolver, base, "child", "canceled", opts)
			} else {
				result, err = workercloseout.FinalizeWorkerSummaryForChild(t.Context(), resolver, base, "child", "path-explorer", opts)
			}
			if !errors.Is(err, failure) {
				t.Fatalf("finalization failure = %v, want original cause", err)
			}
			if result.Summary != "" || result.HintCode != "" {
				t.Fatalf("storage failure produced deliverable completion: %+v", result)
			}
		})
	}
}
