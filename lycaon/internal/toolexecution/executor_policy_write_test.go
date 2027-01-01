package toolexecution_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInstructionWriteUsesOrdinaryApprovalWithExactDiff(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	project := t.TempDir()
	target := filepath.Join(project, "AGENTS.md")
	before := "Initial instructions\n"
	testutil.FailErr(t, "seed instructions", os.WriteFile(target, []byte(before), 0o644))
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create store", err)
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	registry := tools.NewDefaultRegistry()
	writer := &native.WriteTool{Boundary: boundary}
	var executed tools.ToolContext
	testutil.FailErr(t, "register writer", registry.Register("write", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		executed = tc
		return writeFile(writer)(ctx, args, tc)
	}))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), registry, "implement")
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}},
			ActiveRootID:        "root",
			SourceWorkspaceKind: api.SourceWorkspaceKindProject},
		Identity: tools.InvocationIdentity{ProjectID: "project",
			SessionID:  "chat",
			ToolCallID: "first",
			Agent:      "implement"},
	}
	for _, after := range []string{"First approved instructions\n", "Second approved instructions\n"} {
		manager := &asyncHITL{requested: make(chan struct{}, 1)}
		executor.Approvals.SetCheckpointManager(t.Context(), manager, approvalGate)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			_, err := executor.Invoke(ctx, "write", map[string]any{"path": "AGENTS.md", "content": after}, tc)
			done <- err
		}()
		select {
		case <-manager.requested:
		case <-ctx.Done():
			t.Fatal("instruction write did not ask")
		}
		pending, err := os.ReadFile(target)
		testutil.FailErr(t, "read pending instructions", err)
		if string(pending) != before {
			t.Fatal("instructions changed before approval")
		}
		request := manager.request
		if request.Kind != api.CheckpointKindToolApproval || !slices.Contains(request.Decision.Gates(), api.GateAgentPolicyChange) {
			t.Fatalf("wrong approval kind: %+v", request)
		}
		plan, err := hitl.CompileCheckpointApprovalPlan(request)
		testutil.FailErr(t, "compile standard approval", err)
		changes := plan.Presentation.FileChanges
		if len(changes) != 1 || changes[0].Before != before || changes[0].After != after || changes[0].RootID != "root" {
			t.Fatalf("incorrect diff: %+v", changes)
		}
		for _, option := range plan.Options {
			if option.Kind == hitl.ApprovalOptionQuiet {
				t.Fatal("instruction approval offered quiet")
			}
			if option.ID == plan.RecommendedOptionID && option.Rung != hitl.ApprovalRungChat {
				t.Fatalf("instruction approval faces %s, want the task lease", option.Rung)
			}
		}
		manager.approve()
		invokeErr := <-done
		cancel()
		testutil.FailErr(t, "complete approved change", invokeErr)
		current, err := os.ReadFile(target)
		testutil.FailErr(t, "read approved instructions", err)
		if string(current) != after {
			t.Fatalf("approved bytes did not land: %q", current)
		}
		before, tc = after, executed
		tc.Identity.ToolCallID = "next"
	}
}

type preparedBranch struct{}

func (preparedBranch) ValidateMeta(context.Context) error          { return nil }
func (preparedBranch) EnsureParents(context.Context, string) error { return nil }

// A worker's own branch carries the same instruction review as the project, so
// a change that promotion later lands was already approved where it was made.
func TestWorkerBranchInstructionWriteAsksBeforeItLands(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	project, branch := t.TempDir(), t.TempDir()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create store", err)
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register writer", registry.Register("write", writeFile(&native.WriteTool{Boundary: boundary})))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), registry, "implement")
	manager := &asyncHITL{requested: make(chan struct{}, 1)}
	executor.Approvals.SetCheckpointManager(t.Context(), manager, approvalGate)
	target := filepath.Join(branch, "AGENTS.md")
	done := make(chan error, 1)
	go func() {
		_, err := executor.Invoke(t.Context(), "write", map[string]any{"path": "AGENTS.md", "content": "worker instructions\n"}, tools.ToolContext{
			Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}},
				ActiveRootID:        "root",
				WorkerBranchRoot:    branch,
				BranchWorkspace:     preparedBranch{},
				SourceWorkspaceKind: api.SourceWorkspaceKindWorker},
			Identity: tools.InvocationIdentity{ProjectID: "project",
				SessionID:   "worker",
				WorkerJobID: "job",
				ToolCallID:  "branch-write",
				Agent:       "implement"},
		})
		done <- err
	}()
	select {
	case <-manager.requested:
	case err := <-done:
		t.Fatalf("branch instruction write completed without asking: %v", err)
	}
	if !slices.Contains(manager.request.Decision.Gates(), api.GateAgentPolicyChange) {
		t.Fatalf("wrong approval: %+v", manager.request)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("instructions appeared before approval: %v", err)
	}
	manager.approve()
	testutil.FailErr(t, "complete approved change", <-done)
	if current, err := os.ReadFile(target); err != nil || string(current) != "worker instructions\n" {
		t.Fatalf("approved branch instructions = %q, %v", current, err)
	}
	if _, err := os.Lstat(filepath.Join(project, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("worker write reached the project: %v", err)
	}
}

type contentReviewHITL struct {
	asyncHITL
	requests []hitl.CheckpointRequest
	final    string
	reject   bool
}

func (m *contentReviewHITL) RequestCheckpoint(_ context.Context, request hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.requests = append(m.requests, request)
	return &hitl.CheckpointResponse{CheckpointID: "content-review", Status: api.CheckpointStatusPending}, nil
}

func (m *contentReviewHITL) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	if m.reject {
		return &hitl.CheckpointResponse{CheckpointID: id, Status: api.CheckpointStatusRejected,
			ContentResult: &hitl.ContentApplyResolve{Decision: api.ContentApplyReject}}, nil
	}
	decision := api.ContentApplyApprovePartial
	if m.final == "" {
		decision = api.ContentApplyApprove
	}
	return &hitl.CheckpointResponse{CheckpointID: id, Status: api.CheckpointStatusApproved,
		ContentResult: &hitl.ContentApplyResolve{Decision: decision, FinalAfter: m.final}}, nil
}

func TestInstructionContentReviewAuthorizesOnlyComposedBytes(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	root := t.TempDir()
	target := filepath.Join(root, "AGENTS.md")
	testutil.FailErr(t, "seed instructions", os.WriteFile(target, []byte("before\n"), 0o644))
	manager := &contentReviewHITL{final: "human-selected change\n"}
	review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
	testutil.FailErr(t, "create review policy", err)
	testutil.FailErr(t, "require content review", review.PutGlobal(settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{{Path: "AGENTS.md"}}}))
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	writer := &native.WriteTool{Boundary: boundary, ContentApply: &toolhost.ContentApplyService{Mgr: manager, Review: review}}
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register writer", registry.Register("write", writeFile(writer)))
	approvalGate := settings.NewBypassApprovalGate()
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), registry, "implement")
	executor.Approvals.SetCheckpointManager(t.Context(), manager, approvalGate)
	_, err = executor.Invoke(t.Context(), "write", map[string]any{"path": "AGENTS.md", "content": "proposed change\n"}, tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
			ActiveRootID: "root"},
		Identity: tools.InvocationIdentity{SessionID: "chat",
			ToolCallID: "content-write",
			Agent:      "implement"},
	})
	testutil.FailErr(t, "apply reviewed instructions", err)
	if len(manager.requests) != 1 || manager.requests[0].Kind != api.CheckpointKindContentApply {
		t.Fatalf("content review required a duplicate approval: %+v", manager.requests)
	}
	current, err := os.ReadFile(target)
	testutil.FailErr(t, "read approved instructions", err)
	if string(current) != manager.final {
		t.Fatalf("wrote unapproved content: %q", current)
	}
}

type fixedSkips []hitl.ContentReviewSkip

func (f fixedSkips) List(context.Context, string, time.Time) ([]hitl.ContentReviewSkip, error) {
	return f, nil
}

// Leaving a file out of review answers no other question: its write asks for
// exactly what it asks for when no review rule names it.
func TestSkippedReviewLeavesOtherApprovalsAsTheyWere(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	for _, path := range []string{"AGENTS.md", "notes.txt", ".paintedwolf/review.yaml", ".git/config"} {
		t.Run(path, func(t *testing.T) {
			requested := func(rules []settings.ContentReviewRule) []api.CheckpointKind {
				root := t.TempDir()
				review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
				testutil.FailErr(t, "create review policy", err)
				testutil.FailErr(t, "store review rules", review.PutGlobal(settings.ReviewConfig{ReviewPaths: rules}))
				store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
				testutil.FailErr(t, "create approvals", err)
				approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
				boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
				manager := &contentReviewHITL{final: "change\n"}
				writer := &native.WriteTool{Boundary: boundary, ContentApply: &toolhost.ContentApplyService{Mgr: manager, Review: review,
					Skips: fixedSkips{{ContentReviewTarget: hitl.ContentReviewTarget{RootID: "root", Path: path}}}}}
				registry := tools.NewDefaultRegistry()
				testutil.FailErr(t, "register writer", registry.Register("write", writeFile(writer)))
				executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), registry, "coordinator")
				executor.Approvals.SetCheckpointManager(t.Context(), manager, approvalGate)
				// The outcome of the write follows from the answers; only the questions are compared.
				_, _ = executor.Invoke(t.Context(), "write", map[string]any{"path": path, "content": "change\n"}, tools.ToolContext{
					Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
					Identity: tools.InvocationIdentity{SessionID: "chat", ToolCallID: "write", Agent: "implement"},
				})
				kinds := []api.CheckpointKind{}
				for _, request := range manager.requests {
					kinds = append(kinds, request.Kind)
				}
				return kinds
			}
			if with, without := requested([]settings.ContentReviewRule{{Path: "**"}}), requested(nil); !slices.Equal(with, without) {
				t.Fatalf("asked for %v with the skip, %v without a review rule", with, without)
			}
		})
	}
}

type workflowReview struct {
	review *workflowdef.PhaseContentReview
	err    error
}

func (w workflowReview) ContentReview(context.Context, string) (string, *workflowdef.PhaseContentReview, error) {
	return "Release", w.review, w.err
}

// A change lands without a question only when the workflow's review was read
// and does not cover it.
func TestWorkflowReviewPolicyDecidesOnlyWhenRead(t *testing.T) {
	policy := func(review workflowdef.PhaseContentReview) workflowReview { return workflowReview{review: &review} }
	for name, tc := range map[string]struct {
		workflow workflowReview
		asks     bool
		named    string
		refused  bool
	}{
		"no policy":             {},
		"policy of none":        {workflow: policy(workflowdef.PhaseContentReview{None: true})},
		"policy elsewhere":      {workflow: policy(workflowdef.PhaseContentReview{Paths: []string{"docs/**"}})},
		"policy for other tool": {workflow: policy(workflowdef.PhaseContentReview{Tools: []string{"restore_version"}})},
		"policy covers path":    {workflow: policy(workflowdef.PhaseContentReview{Paths: []string{"src/**"}}), asks: true, named: "Release"},
		"policy covers all":     {workflow: policy(workflowdef.PhaseContentReview{}), asks: true, named: "Release"},
		"policy unreadable":     {workflow: workflowReview{err: errors.New("store unavailable")}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "src", "main.txt")
			testutil.FailErr(t, "create source folder", os.MkdirAll(filepath.Dir(target), 0o755))
			testutil.FailErr(t, "seed source", os.WriteFile(target, []byte("before\n"), 0o644))
			review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
			testutil.FailErr(t, "create review policy", err)
			manager := &contentReviewHITL{final: "reviewed\n"}
			writer := &native.WriteTool{
				Boundary:     sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t)),
				ContentApply: &toolhost.ContentApplyService{Mgr: manager, Review: review, Workflow: tc.workflow},
			}
			_, err = writer.Apply(t.Context(), native.WriteInput{Path: "src/main.txt", Content: "proposed\n", Admission: native.WriteConversational}, tools.ToolContext{
				Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
				Identity: tools.InvocationIdentity{SessionID: "chat", ToolCallID: "write", Agent: "implement"},
			})
			want := "proposed\n"
			if tc.asks {
				want = "reviewed\n"
			}
			if tc.refused {
				want = "before\n"
				if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.WorkflowReviewUnread {
					t.Fatalf("write while the review is unread = %v", err)
				}
			} else {
				testutil.FailErr(t, "write", err)
			}
			current, err := os.ReadFile(target)
			testutil.FailErr(t, "read source", err)
			if string(current) != want {
				t.Fatalf("file holds %q, want %q", current, want)
			}
			wantRequests := 0
			if tc.asks {
				wantRequests = 1
			}
			if len(manager.requests) != wantRequests {
				t.Fatalf("review requests = %d (%+v), want %d", len(manager.requests), manager.requests, wantRequests)
			}
			if tc.asks && manager.requests[0].ContentApply.Workflow != tc.named {
				t.Fatalf("review names %q as the workflow that asks, want %q", manager.requests[0].ContentApply.Workflow, tc.named)
			}
		})
	}
}

type absentRestoreLedger struct {
	tools.SourceFileHistory
	head   sourceledger.BranchHead
	absent sourceledger.RestorableVersion
}

func (l absentRestoreLedger) ResolveHead(context.Context, string, sourcebranch.ID, string, string) (sourceledger.BranchHead, error) {
	return l.head, nil
}

func (l absentRestoreLedger) ResolveDeletedPath(context.Context, string, sourcebranch.ID, string, string) (sourceledger.DeletedPath, error) {
	return sourceledger.DeletedPath{}, sourceledger.ErrHistoryNotFound
}

func (l absentRestoreLedger) ReadRestorableVersion(context.Context, string, string) (sourceledger.RestorableVersion, error) {
	return l.absent, nil
}

// A workflow requiring review holds absent restores and binary writes before
// the file changes, just as it holds text edits.
func TestWorkflowReviewCoversAbsentRestoreAndBinaryWrites(t *testing.T) {
	reviewAll := workflowReview{review: &workflowdef.PhaseContentReview{}}
	reviewUnread := workflowReview{err: errors.New("store unavailable")}

	t.Run("restore_version to absent", func(t *testing.T) {
		for name, tc := range map[string]struct {
			workflow   workflowReview
			reject     bool
			wantCode   policycode.Code
			wantExists bool
			wantAsks   int
		}{
			"declined keeps file": {workflow: reviewAll, reject: true, wantCode: policycode.ContentApplyRejected, wantExists: true, wantAsks: 1},
			"approved removes":    {workflow: reviewAll, wantExists: false, wantAsks: 1},
			"unread refuses":      {workflow: reviewUnread, wantCode: policycode.WorkflowReviewUnread, wantExists: true, wantAsks: 0},
		} {
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				target := filepath.Join(root, "src", "main.txt")
				testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(target), 0o755))
				testutil.FailErr(t, "seed file", os.WriteFile(target, []byte("before\n"), 0o644))
				review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
				testutil.FailErr(t, "create review store", err)
				manager := &contentReviewHITL{reject: tc.reject}
				restorer := &native.RestoreVersionTool{
					Boundary:     sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t)),
					ContentApply: &toolhost.ContentApplyService{Mgr: manager, Review: review, Workflow: tc.workflow},
				}
				ledger := absentRestoreLedger{
					head:   sourceledger.BranchHead{FileID: "f1", VersionID: "v2", RootID: "root", Path: "src/main.txt", State: api.SourceVersionStateContent},
					absent: sourceledger.RestorableVersion{ID: "v1", FileID: "f1", RootID: "root", Path: "src/main.txt", State: api.SourceVersionStateAbsent},
				}
				_, err = restorer.Run(t.Context(), map[string]any{"path": "src/main.txt", "version_id": "v1"}, tools.ToolContext{
					Source: tools.InvocationSource{
						Roots:        []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
						ActiveRootID: "root",
						History:      tools.SourceHistory{Files: ledger},
					},
					Identity: tools.InvocationIdentity{SessionID: "chat", ToolCallID: "restore", Agent: "implement"},
				})
				if tc.wantCode != (policycode.Code{}) {
					if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != tc.wantCode {
						t.Fatalf("restore error = %v, want %v", err, tc.wantCode)
					}
				} else {
					testutil.FailErr(t, "restore", err)
				}
				_, statErr := os.Stat(target)
				if exists := statErr == nil; exists != tc.wantExists {
					t.Fatalf("file exists = %v (err=%v), want %v", exists, statErr, tc.wantExists)
				}
				if len(manager.requests) != tc.wantAsks {
					t.Fatalf("review requests = %d, want %d", len(manager.requests), tc.wantAsks)
				}
				if tc.wantAsks > 0 && manager.requests[0].ContentApply.Workflow != "Release" {
					t.Fatalf("workflow = %q, want Release", manager.requests[0].ContentApply.Workflow)
				}
			})
		}
	})

	t.Run("binary pinned write", func(t *testing.T) {
		payload := []byte{0x00, 0x01, 0xff, 0xfe}
		for name, tc := range map[string]struct {
			workflow  workflowReview
			reject    bool
			wantCode  policycode.Code
			wantBytes []byte
			wantAsks  int
		}{
			"declined keeps file": {workflow: reviewAll, reject: true, wantCode: policycode.ContentApplyRejected, wantBytes: nil, wantAsks: 1},
			"approved writes":     {workflow: reviewAll, wantBytes: payload, wantAsks: 1},
			"unread refuses":      {workflow: reviewUnread, wantCode: policycode.WorkflowReviewUnread, wantBytes: nil, wantAsks: 0},
		} {
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				target := filepath.Join(root, "src", "blob.bin")
				testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(target), 0o755))
				review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
				testutil.FailErr(t, "create review store", err)
				manager := &contentReviewHITL{reject: tc.reject}
				boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
				writer := &native.WriteTool{
					Boundary:     boundary,
					ContentApply: &toolhost.ContentApplyService{Mgr: manager, Review: review, Workflow: tc.workflow},
				}
				tctx := tools.ToolContext{
					Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
					Identity: tools.InvocationIdentity{SessionID: "chat", ToolCallID: "write-bin", Agent: "implement"},
				}
				pin, err := (native.ExecutionRevisions{Boundary: boundary}).CaptureDestination(t.Context(), tctx, "src/blob.bin")
				testutil.FailErr(t, "capture destination", err)
				_, err = writer.Apply(t.Context(), native.WriteInput{
					Path:        "src/blob.bin",
					Admission:   native.WriteExecutionPinned,
					Destination: pin,
					Exact:       true,
					Bytes:       payload,
				}, tctx)
				if tc.wantCode != (policycode.Code{}) {
					if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != tc.wantCode {
						t.Fatalf("binary write error = %v, want %v", err, tc.wantCode)
					}
				} else {
					testutil.FailErr(t, "binary write", err)
				}
				got, readErr := os.ReadFile(target)
				if tc.wantBytes == nil {
					if !os.IsNotExist(readErr) {
						t.Fatalf("file should not exist, got %x (err=%v)", got, readErr)
					}
				} else {
					testutil.FailErr(t, "read binary", readErr)
					if !bytes.Equal(got, tc.wantBytes) {
						t.Fatalf("file bytes = %x, want %x", got, tc.wantBytes)
					}
				}
				if len(manager.requests) != tc.wantAsks {
					t.Fatalf("review requests = %d, want %d", len(manager.requests), tc.wantAsks)
				}
				if tc.wantAsks > 0 && manager.requests[0].ContentApply.Workflow != "Release" {
					t.Fatalf("workflow = %q, want Release", manager.requests[0].ContentApply.Workflow)
				}
			})
		}
	})
}

func reviewWriteFixture(ctx context.Context, args map[string]any, tc tools.ToolContext) error {
	path, _ := args["path"].(string)
	content, _ := args["content"].(string)
	return tc.ReviewFileChanges(ctx, tools.FileChange{Path: filepath.Join(tc.ActiveRootPath(), path), Preview: api.ApprovalFileChange{Path: path, Operation: "write", After: content}})
}

func TestFileChangeApprovalDeduplicatesPathsAndRetainsIndexPreviews(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	root := t.TempDir()
	path := filepath.Join(root, "AGENTS.md")
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create store", err)
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register prepared review", registry.Register("write", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		return "reviewed", tc.ReviewFileChanges(ctx,
			tools.FileChange{Path: path, Preview: api.ApprovalFileChange{Path: "AGENTS.md", Operation: "write", Before: "before", After: "after"}},
			tools.FileChange{Path: path, Preview: api.ApprovalFileChange{Path: "AGENTS.md", Target: "index", Operation: "write", Before: "before", After: "after"}},
		)
	}))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), registry, "implement")
	manager := &asyncHITL{requested: make(chan struct{}, 1)}
	executor.Approvals.SetCheckpointManager(t.Context(), manager, approvalGate)
	ctx := t.Context()
	done := make(chan error, 1)
	go func() {
		_, err := executor.Invoke(ctx, "write", map[string]any{"path": "AGENTS.md", "content": "after"}, tools.ToolContext{
			Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
				ActiveRootID:        "root",
				SourceWorkspaceKind: api.SourceWorkspaceKindProject},
			Identity: tools.InvocationIdentity{ProjectID: "project",
				SessionID:  "chat",
				ToolCallID: "review",
				Agent:      "implement"},
		})
		done <- err
	}()
	select {
	case <-manager.requested:
	case err := <-done:
		t.Fatalf("prepared review completed without asking: %v", err)
	case <-ctx.Done():
		t.Fatal("prepared review did not ask")
	}
	action := manager.request.ProposedAction
	if len(action.Invocation.Files) != 1 || action.Invocation.Files[0] != path || len(action.Invocation.ResolvedFiles) != 1 || action.Invocation.ResolvedFiles[0] != fspath.CanonicalPath(path) || len(action.Mutations.AgentPolicy) != 1 || len(action.Mutations.FileChanges) != 2 || action.Mutations.FileChanges[1].Target != "index" {
		t.Fatalf("prepared review lost or duplicated evidence: %+v", action)
	}
	manager.approve()
	testutil.FailErr(t, "complete review", <-done)
}

func TestCommandInstructionGrantUsesOneOrdinaryApproval(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "0")
	stageApprovals(t, settings.ApprovalEffectAsk)
	root := t.TempDir()
	path := filepath.Join(root, "AGENTS.md")
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create store", err)
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	reg := tools.NewDefaultRegistry()
	var executed tools.ToolContext
	testutil.FailErr(t, "register command", reg.Register("command", func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		executed = tc
		return "done", nil
	}))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), reg, "implement")
	manager := &separateReviewHITL{asyncHITL: asyncHITL{requested: make(chan struct{}, 2)}}
	executor.Approvals.SetCheckpointManager(t.Context(), manager, approvalGate)
	ctx := t.Context()
	done := make(chan error, 1)
	go func() {
		_, err := executor.Invoke(ctx, "command", map[string]any{"command": "touch AGENTS.md", "capability_request": map[string]any{"write_root": path}}, tools.ToolContext{
			Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
				ActiveRootID: "root"},
			Identity: tools.InvocationIdentity{SessionID: "chat",
				ToolCallID: "policy-command",
				Agent:      "implement"},
		})
		done <- err
	}()
	select {
	case <-manager.requested:
	case <-ctx.Done():
		t.Fatal("policy command did not ask")
	}
	if !slices.Contains(manager.request.Decision.Gates(), api.GateAgentPolicyChange) || manager.request.ProposedAction.Presentation.Command != "touch AGENTS.md" {
		t.Fatalf("incorrect command ask: %+v", manager.request)
	}
	manager.approve()
	select {
	case err := <-done:
		testutil.FailErr(t, "execute approved command", err)
	case <-manager.requested:
		t.Fatalf("approved policy command requested another checkpoint: decision=%+v matches=%+v", manager.request.Decision, manager.request.ApprovalMatches)
	case <-ctx.Done():
		t.Fatal("approved policy command did not finish")
	}
	if len(manager.requested) != 0 {
		t.Fatal("command required duplicate approvals")
	}
	if len(executed.Files.PolicyWriteGrants) != 1 || executed.Files.PolicyWriteGrants[0].Subtree {
		t.Fatalf("incorrect instruction authority: %+v", executed.Files.PolicyWriteGrants)
	}
	if len(approvalGate.ListGrants("chat")) != 0 {
		t.Fatal("instruction command installed a reusable grant")
	}
}

func TestCoordinatorInvestigateOverlayWriteReachesAgentPolicyApproval(t *testing.T) {
	stageApprovals(t, settings.ApprovalEffectAsk)
	project := t.TempDir()
	overlayDir := filepath.Join(project, settingsoverlay.DirName())
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlayDir, 0o755))
	target := filepath.Join(overlayDir, settingsoverlay.BasenameIgnores)
	before := "version: 1\nfindings: []\n"
	testutil.FailErr(t, "seed ignores", os.WriteFile(target, []byte(before), 0o644))

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create store", err)
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	scopes, err := sandbox.LoadPathScopes()
	testutil.FailErr(t, "load path scopes", err)
	boundary.SetPathScopes(scopes)
	registry := tools.NewDefaultRegistry()
	writer := &native.WriteTool{Boundary: boundary}
	testutil.FailErr(t, "register writer", registry.Register("write", writeFile(writer)))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), registry, "implement")

	after := "version: 1\nfindings:\n  - id: canary-ignore\n    path: test.go\n"
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}},
			ActiveRootID:        "root",
			SourceWorkspaceKind: api.SourceWorkspaceKindProject},
		Identity: tools.InvocationIdentity{ProjectID: "project",
			SessionID:  "chat",
			ToolCallID: "coord-write-ignore",
			Agent:      "coordinator"},
		Turn: tools.InvocationTurn{TurnSurfaceID: toolcontract.SurfaceImplementInvestigate},
	}

	manager := &asyncHITL{requested: make(chan struct{}, 1)}
	executor.Approvals.SetCheckpointManager(t.Context(), manager, approvalGate)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		_, err := executor.Invoke(ctx, "write", map[string]any{
			"path":    settingsoverlay.Rel(settingsoverlay.BasenameIgnores),
			"content": after,
		}, tc)
		done <- err
	}()
	select {
	case <-manager.requested:
	case err := <-done:
		t.Fatalf("coordinator overlay write completed without asking: %v", err)
	case <-ctx.Done():
		t.Fatal("coordinator overlay write did not ask")
	}
	request := manager.request
	if request.Kind != api.CheckpointKindToolApproval || !slices.Contains(request.Decision.Gates(), api.GateAgentPolicyChange) {
		t.Fatalf("wrong approval kind: %+v", request)
	}
	manager.approve()
	testutil.FailErr(t, "execute approved write", <-done)
	written, err := os.ReadFile(target)
	testutil.FailErr(t, "read written ignores", err)
	if string(written) != after {
		t.Fatalf("content = %q want %q", string(written), after)
	}
	testutil.FailErr(t, "check format after ignores write", settingsoverlay.CheckFormat(project))
}

func writeFile(writer *native.WriteTool) func(context.Context, map[string]any, tools.ToolContext) (string, error) {
	return func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		_, err := writer.Apply(ctx, native.WriteInput{Path: args["path"].(string), Content: args["content"].(string), Admission: native.WriteConversational}, tc)
		return "", err
	}
}

type recordingApproveHITL struct {
	hitl.CheckpointManager
	requests []hitl.CheckpointRequest
}

func (m *recordingApproveHITL) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.requests = append(m.requests, req)
	return &hitl.CheckpointResponse{CheckpointID: "cp-1", Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true}}, nil
}

func (m *recordingApproveHITL) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (m *recordingApproveHITL) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}

func (m *recordingApproveHITL) PollCheckpoint(_ context.Context, id string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{CheckpointID: id, Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true}}, nil
}

func TestPromoteOverlayWithWriteAskRuleAsksOnceShowingSuppliedContent(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "shared.txt")
	testutil.FailErr(t, "seed file", os.WriteFile(target, []byte("before\n"), 0o644))

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create approval store", err)
	testutil.FailErr(t, "add write ask rule", store.PutGlobal(settings.ApprovalConfig{
		Rules: []settings.ApprovalRule{{
			Category: settings.ApprovalCategoryTool,
			Pattern:  settings.ToolClassWrite,
			Effect:   settings.ApprovalEffectAsk,
		}},
	}))
	approvalGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))

	t.Run("supplied content asks once and shows the content", func(t *testing.T) {
		registry := tools.NewDefaultRegistry()
		testutil.FailErr(t, "register promote_overlay", registry.Register("promote_overlay", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
			return "promoted", tc.ReviewFileChanges(ctx, tools.ContentChange(tc, target, tools.FileBeforeBytes([]byte("before\n"), true), []byte("coordinator-merged\n")))
		}))
		executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), registry, "coordinator")
		mgr := &recordingApproveHITL{}
		executor.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)

		_, err := executor.Invoke(t.Context(), "promote_overlay", map[string]any{
			"overlay_id": "ov-1",
			"resolutions": []any{
				map[string]any{"path": "shared.txt", "action": "keep_both", "content": "coordinator-merged\n"},
			},
		}, tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:               []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
				ActiveRootID:        "root",
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			},
			Identity: tools.InvocationIdentity{
				ProjectID:  "project",
				SessionID:  "chat",
				ToolCallID: "promote-1",
				Agent:      "coordinator",
			},
		})
		testutil.FailErr(t, "invoke promote_overlay", err)
		if len(mgr.requests) != 1 {
			t.Fatalf("checkpoint requests = %d, want 1", len(mgr.requests))
		}
		changes := mgr.requests[0].ProposedAction.Mutations.FileChanges
		if len(changes) != 1 || changes[0].Before != "before\n" || changes[0].After != "coordinator-merged\n" {
			t.Fatalf("checkpoint FileChanges = %+v, want before/after content shown in the single question", changes)
		}
	})

	t.Run("worker-only promotion still asks once under write ask", func(t *testing.T) {
		registry := tools.NewDefaultRegistry()
		testutil.FailErr(t, "register promote_overlay", registry.Register("promote_overlay", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
			return "promoted", tc.ReviewFileChanges(ctx)
		}))
		executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), approvalGate), registry, "coordinator")
		mgr := &recordingApproveHITL{}
		executor.Approvals.SetCheckpointManager(t.Context(), mgr, approvalGate)

		_, err := executor.Invoke(t.Context(), "promote_overlay", map[string]any{
			"overlay_id": "ov-2",
		}, tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:               []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
				ActiveRootID:        "root",
				SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			},
			Identity: tools.InvocationIdentity{
				ProjectID:  "project",
				SessionID:  "chat",
				ToolCallID: "promote-2",
				Agent:      "coordinator",
			},
		})
		testutil.FailErr(t, "invoke promote_overlay", err)
		if len(mgr.requests) != 1 {
			t.Fatalf("checkpoint requests = %d, want 1", len(mgr.requests))
		}
	})
}

type observedSkips struct {
	files fixedSkips
	calls int
	err   error
}

func (s *observedSkips) List(context.Context, string, time.Time) ([]hitl.ContentReviewSkip, error) {
	s.calls++
	return s.files, s.err
}

func TestFolderReviewExceptionsStayWithTheirFile(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "src")
	testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o700))
	review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
	testutil.FailErr(t, "create policy", err)
	testutil.FailErr(t, "write rules", review.PutGlobal(settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{{Path: "src/*.go"}}}))
	var skips fixedSkips
	for _, name := range []string{"a.go", "b.go"} {
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, name), []byte("package src"), 0o600))
		skips = append(skips, hitl.ContentReviewSkip{ContentReviewTarget: hitl.ContentReviewTarget{RootID: "root", Path: "src/" + name}})
	}
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"}}
	placer := tools.NewFilePlacer(tc)
	change := tools.FileChange{Path: dir, Folder: true}
	for _, test := range []struct {
		name                                    string
		exceptions                              fixedSkips
		broken, interrupted, workflow, required bool
	}{
		{name: "one sibling", exceptions: skips[:1], required: true},
		{name: "both siblings", exceptions: skips},
		{name: "interrupted walk", exceptions: skips, interrupted: true, required: true},
		{name: "partial exception list", exceptions: skips, broken: true, required: true},
		{name: "workflow first", exceptions: skips, workflow: true, required: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := &observedSkips{files: test.exceptions}
			if test.broken {
				source.err = errors.New("interrupted list")
			}
			svc := &toolhost.ContentApplyService{Review: review, Skips: source}
			wantName, wantCalls := "", 1
			if test.workflow {
				svc.Workflow = workflowReview{review: &workflowdef.PhaseContentReview{}}
				wantName, wantCalls = "Release", 0
			}
			walk, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.interrupted {
				cancel()
			}
			var action hitl.ProposedAction
			action.Scope = hitl.ActionScope{ProjectID: "project", ProjectDir: root, Folders: tc.RuleFolders()}
			action.Invocation.Places = []projectroot.FilePlaces{placer.OfChange(walk, change, dir), {Own: placer.Of(filepath.Join(root, "notes"))}}
			name, required, err := svc.ReviewNeedForChanges(t.Context(), "delete", action, []tools.FileChange{change, {Path: filepath.Join(root, "notes")}})
			testutil.FailErr(t, "review folder", err)
			if name != wantName || required != test.required || source.calls != wantCalls {
				t.Fatalf("workflow %q required %t reads %d, want %q %t %d", name, required, source.calls, wantName, test.required, wantCalls)
			}
		})
	}
}
