package toolexecution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type nativeProgressFixture struct{ store progress.Store }

func (p nativeProgressFixture) ProgramProgressState(ctx context.Context, id string) (progress.PrerequisiteState, error) {
	snap, err := p.store.Snapshot(ctx, id)
	if err != nil {
		return progress.PrerequisiteState{}, err
	}
	return progress.PrerequisiteState{
		SessionID:     id,
		RootSessionID: id,
		Missing:       snap.Missing(),
		OpenSteps:     snap.OpenStepCount(),
	}, nil
}

type nativeStartFunc func(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error

func (f nativeStartFunc) BeforeNativeOwner(ctx context.Context, b toolcontract.BoundOperation, call string, review toolcontract.ReviewedOperationInputs) error {
	return f(ctx, b, call, review)
}

func (nativeStartFunc) BeforeNativeApprovalWait(context.Context, toolcontract.BoundOperation, string) {
}

func TestNativeEntryFreezesInputsUsesActualReadDoorAndRecordsInvokedNoMutation(t *testing.T) {
	for _, tool := range []string{"command", "verify"} {
		t.Run(tool, func(t *testing.T) { nativeReadAdmissionFixture(t, "input", tool) })
	}
}

func nativeReadAdmissionFixture(t *testing.T, inputPath, modelTool string) {
	t.Helper()
	parent, tc := frameFixture(t)
	root := tc.ActiveRootPath()
	testutil.FailErr(t, "seed original", os.WriteFile(filepath.Join(root, inputPath), []byte("original bytes"), 0600))
	testutil.FailErr(t, "seed changed", os.WriteFile(filepath.Join(root, "changed"), []byte("wrong bytes"), 0600))
	classes, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{ID: "fixture", CommandEffects: classes}})
	executor := NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), tools.NewDefaultRegistry(), "fixture")
	// Both real preinvoke anchors must see the submitted command envelope,
	// independently of the raw native path handed to the existing read door.
	var observationRules []*oar.Rule
	for _, anchor := range []string{oar.AnchorToolPreInvoke, oar.AnchorToolHandler} {
		observationRules = append(observationRules, &oar.Rule{ID: anchor, Code: policycodetest.Declare(t, anchor), Kind: oar.KindPolicy, Anchor: anchor, Effect: oarcore.EffectBlock, Enforcement: "enforce", When: `tool != "` + modelTool + `" || paintedwolf.native_operation != "read" || paintedwolf.tool_arg_string("command") != "fixture" || paintedwolf.tool_arg_string("path") != ""`})
	}
	pipeline := oar.NewGuardPipeline(oar.NewRuleSet(observationRules), nil, nil)
	pipeline.EnableAnchor(oar.AnchorToolPreInvoke)
	pipeline.EnableAnchor(oar.AnchorToolHandler)
	executor.Rejections.SetBlockPlane(&toolfeedback.BlockPlane{Pipeline: pipeline})
	definition := nativeDefinition(t, "read")
	surface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{ProfileID: "fixture"}, []toolcontract.OperationDefinition{definition})
	testutil.FailErr(t, "freeze actual profile", err)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: modelTool, Arguments: map[string]any{"command": "fixture"}}, stageMemory(t, 64<<20))
	testutil.FailErr(t, "freeze frame", err)
	t.Cleanup(frame.Close)
	child := parent
	child.Identity.ExecutionID = "child"
	child.Identity.ParentExecutionID = "parent"
	bound, err := toolcontract.BindOperation(definition, child, "cat", definition.Facts().Commands[0].Effects[0].Mode, nil)
	testutil.FailErr(t, "bind native read", err)
	owner := progresstest.New(t, parent.SessionID)
	progresstest.SeedRows(t, owner, parent.SessionID, progress.RowSpec{Label: "Inspect"})
	args := map[string]any{"path": inputPath}
	prepared, invoked := false, false
	var stdout bytes.Buffer
	effect := NativeEffect{Operation: bound, Stage: toolcontract.ExecutionStage{ExecutionID: "child", OperationID: "read", Argv: []string{"cat", inputPath}}, Arguments: args, Streams: commandprogram.Streams{Output: &stdout}}
	effect.PrepareReviewed = func(ctx context.Context, resolved map[string]any, actual tools.ToolContext) (PreparedNativeEffect, error) {
		args["path"] = "changed"
		path := resolved["path"].(string)
		paths, err := projectpaths.NewProgramPaths(ctx, boundary, actual, ".")
		if err != nil {
			return PreparedNativeEffect{}, err
		}
		nativePath, err := paths.Bind(ctx, path, false)
		if err != nil {
			return PreparedNativeEffect{}, err
		}
		prepared = true
		return PreparedNativeEffect{Operation: bound, InvokeOwner: func(ctx context.Context, actual tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
			invoked = true
			if _, ok := people.Caller(ctx); ok {
				t.Fatal("native owner saw the request caller")
			}
			file, err := nativePath.Open()
			if err != nil {
				return toolcontract.ProducerResult{}, err
			}
			defer file.Close()
			data, err := io.ReadAll(file)
			if err != nil || string(data) != "original bytes" {
				t.Fatalf("executed unreviewed input %q: %v", data, err)
			}
			if _, err := streams.Output.Write(data); err != nil {
				return toolcontract.ProducerResult{}, err
			}
			return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
		}}, nil
	}
	starts := 0
	observer := nativeStartFunc(func(_ context.Context, actual toolcontract.BoundOperation, call string, review toolcontract.ReviewedOperationInputs) error {
		decoded, release, decodeErr := review.Arguments(t.Context(), stageMemory(t, 64<<20))
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		defer release()
		if decoded["path"] != inputPath || len(review.ArgumentsDigest()) != 64 {
			t.Fatalf("unfrozen review: %+v", review)
		}
		if !prepared || invoked || actual.Invocation().Identity.ExecutionID != "child" || call != "actual-model-call" {
			t.Fatal("start marker ordering/identity changed")
		}
		starts++
		return nil
	})
	admission := stageMemory(t, 64<<20)
	// The request that started the turn had a caller; the agent's effect does not.
	callerCtx := people.WithCaller(t.Context(), people.Person{ID: "person-1", Role: api.PersonRoleOwner})
	result, err := executor.InvokeNative(callerCtx, frame, surface, admission, nativeProgressFixture{owner}, observer, effect, tc)
	testutil.FailErr(t, "invoke actual native read binding", err)
	if !result.OwnerInvoked || !result.OutputPublishable || result.Producer.EffectCertainty != toolcontract.EffectNone || starts != 1 || admission.InUse().State != 0 || stdout.String() != "original bytes" {
		t.Fatalf("lost invoked/read distinction or reservation: %+v held%d", result, admission.InUse().State)
	}
	invoked = false
	denial := errors.New("start record refused")
	result, err = executor.InvokeNative(t.Context(), frame, surface, stageMemory(t, 64<<20), nativeProgressFixture{owner}, nativeStartFunc(func(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error {
		return denial
	}), effect, tc)
	if !errors.Is(err, denial) || result.OwnerInvoked || invoked {
		t.Fatalf("owner dispatched without start record: %+v %v", result, err)
	}
	result, err = executor.InvokeNative(t.Context(), frame, surface, stageMemory(t, 64<<20), nativeProgressFixture{owner}, nativeStartFunc(func(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error {
		frame.Close()
		return nil
	}), effect, tc)
	if err == nil || result.OwnerInvoked || invoked {
		t.Fatalf("owner dispatched after frame closed at marker: %+v %v", result, err)
	}
}

func TestNativeOwnerRevalidatesLiveDenyAfterStartRecorder(t *testing.T) {
	testNativeOwnerPolicyAfterRecorder(t, []string{"allowed", "late-deny", "recovery"})
}

func TestNativeOwnerReviewsNewRequirementAfterStartRecorder(t *testing.T) {
	testNativeOwnerPolicyAfterRecorder(t, []string{"late-ask", "deny-during-review", "recovery"})
}

func TestNativeOwnerRechecksFrameAfterNewRecorderReview(t *testing.T) {
	testNativeOwnerPolicyAfterRecorder(t, []string{"frame-close-during-review"})
}

func testNativeOwnerPolicyAfterRecorder(t *testing.T, phases []string) {
	t.Helper()
	parent, tc := frameFixture(t)
	root := tc.ActiveRootPath()
	testutil.FailErr(t, "seed read target", os.WriteFile(filepath.Join(root, "input"), []byte("authorized bytes"), 0600))
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create live policy store", err)
	// Quiet discretionary policy must still enforce an explicit user deny.
	neverAsk := true
	testutil.FailErr(t, "configure quiet policy", store.PutGlobal(settings.ApprovalConfig{NeverAsk: &neverAsk}))
	classes, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{ID: "fixture", CommandEffects: classes}})
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	executor := NewExecutor(NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate), tools.NewDefaultRegistry(), "fixture")
	definition := nativeDefinition(t, "read")
	surface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{ProfileID: "fixture"}, []toolcontract.OperationDefinition{definition})
	testutil.FailErr(t, "freeze native surface", err)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "cat input"}}, stageMemory(t, 64<<20))
	testutil.FailErr(t, "capture native frame", err)
	t.Cleanup(frame.Close)
	progressStore := progresstest.New(t, parent.SessionID)
	progresstest.SeedRows(t, progressStore, parent.SessionID, progress.RowSpec{Label: "Inspect"})
	for _, phase := range phases {
		t.Run(phase, func(t *testing.T) {
			testutil.FailErr(t, "clear only fixture policy", store.PutProject(root, settings.ApprovalConfig{}))
			testutil.FailErr(t, "reset quiet policy", store.PutGlobal(settings.ApprovalConfig{NeverAsk: &neverAsk}))
			child := parent
			child.Identity.ExecutionID, child.Identity.ParentExecutionID = phase, parent.Identity.ExecutionID
			bound, err := toolcontract.BindOperation(definition, child, "cat", definition.Facts().Commands[0].Effects[0].Mode, nil)
			testutil.FailErr(t, "bind fresh native read", err)
			var output bytes.Buffer
			entered, recorded := false, 0
			asks := 0
			needsReview := phase == "late-ask" || phase == "deny-during-review" || phase == "frame-close-during-review"
			manager := &nativeRecorderReviewManager{invariantCheckpointMgr: invariantCheckpointMgr{status: hitl.DecisionStatusApproved, result: &hitl.DecisionResult{Approved: true}}}
			manager.onRequest = func(req hitl.CheckpointRequest) {
				asks++
				if !needsReview || asks != 1 || recorded != 1 || entered || output.Len() != 0 {
					t.Fatalf("review was repeated, misplaced, or followed an effect: phase=%s asks=%d recorded=%d entered=%t", phase, asks, recorded, entered)
				}
				matched := false
				for _, rule := range req.ApprovalMatches {
					matched = matched || (rule.Category == "tool" && rule.Pattern == "read")
				}
				if !matched {
					t.Fatal("new read requirement was absent from actual review")
				}
				if phase == "frame-close-during-review" {
					frame.Close()
				}
				if phase == "deny-during-review" {
					overlayDir := filepath.Join(root, ".paintedwolf")
					testutil.FailErr(t, "create overlay dir", os.MkdirAll(overlayDir, 0o755))
					testutil.FailErr(t, "install deny during approval", os.WriteFile(filepath.Join(overlayDir, "approvals.yaml"), []byte("rules:\n  - category: tool\n    pattern: read\n    effect: deny\n"), 0o600))
				}
			}
			executor.Approvals.SetCheckpointManager(t.Context(), manager, gate)
			t.Cleanup(func() {
				testutil.FailErr(t, "release fixture egress resolver", executor.Approvals.ReleaseEgressResolver(context.Background()))
			})
			effect := NativeEffect{Operation: bound, Stage: toolcontract.ExecutionStage{ExecutionID: phase, OperationID: "read", Argv: []string{"cat", "input"}}, Arguments: map[string]any{"path": "input"}, Streams: commandprogram.Streams{Output: &output}}
			effect.PrepareReviewed = func(ctx context.Context, args map[string]any, actual tools.ToolContext) (PreparedNativeEffect, error) {
				paths, err := projectpaths.NewProgramPaths(ctx, boundary, actual, ".")
				if err != nil {
					return PreparedNativeEffect{}, err
				}
				path, err := paths.Bind(ctx, args["path"].(string), false)
				if err != nil {
					return PreparedNativeEffect{}, err
				}
				return PreparedNativeEffect{Operation: bound, InvokeOwner: func(ctx context.Context, actual tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					entered = true
					file, err := path.Open()
					if err != nil {
						return toolcontract.ProducerResult{}, err
					}
					defer file.Close()
					_, err = io.Copy(streams.Output, file)
					return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, err
				}}, nil
			}
			observer := nativeStartFunc(func(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error {
				recorded++
				overlayDir := filepath.Join(root, ".paintedwolf")
				if phase == "late-deny" {
					if err := os.MkdirAll(overlayDir, 0o755); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(overlayDir, "approvals.yaml"), []byte("rules:\n  - category: tool\n    pattern: read\n    effect: deny\n"), 0o600)
				}
				if needsReview {
					if err := os.MkdirAll(overlayDir, 0o755); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(overlayDir, "approvals.yaml"), []byte("never_ask: false\nrules:\n  - category: tool\n    pattern: read\n    effect: ask\n"), 0o600)
				}
				return nil
			})
			memory := stageMemory(t, 64<<20)
			result, err := executor.InvokeNative(t.Context(), frame, surface, memory, nativeProgressFixture{progressStore}, observer, effect, tc)
			if recorded != 1 || memory.InUse().State != 0 {
				t.Fatalf("fixture missed recorder or retained invocation state: recorded=%d state=%d", recorded, memory.InUse().State)
			}
			if needsReview && asks != 1 {
				t.Fatalf("new requirement did not receive exactly one review: %d", asks)
			}
			if phase == "frame-close-during-review" {
				if err == nil || entered || result.OwnerInvoked || result.OutputPublishable || output.Len() != 0 {
					t.Fatalf("closed frame resumed through approved card: err=%v entered=%t result=%+v output=%q", err, entered, result, output.String())
				}
				return
			}
			if phase == "late-deny" || phase == "deny-during-review" {
				reject := toolrejection.AsToolReject(err)
				if reject == nil || reject.Code != policycode.ApprovalRuleDenied || entered || result.OwnerInvoked || result.OutputPublishable || output.Len() != 0 {
					t.Fatalf("late deny reached native owner: err=%v entered=%t result=%+v output=%q", err, entered, result, output.String())
				}
				return
			}
			testutil.FailErr(t, "invoke authorized native read", err)
			if !entered || !result.OwnerInvoked || !result.OutputPublishable || output.String() != "authorized bytes" {
				t.Fatalf("authorized workflow failed: entered=%t result=%+v output=%q", entered, result, output.String())
			}
		})
	}
}

// The callback models a policy change while a human card is outstanding. The
// existing fixture supplies its explicit reply; every card is observed separately.
type nativeRecorderReviewManager struct {
	invariantCheckpointMgr
	onRequest func(hitl.CheckpointRequest)
}

func (m *nativeRecorderReviewManager) RequestCheckpoint(ctx context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.onRequest(req)
	return m.invariantCheckpointMgr.RequestCheckpoint(ctx, req)
}

type nativeWaitObserver struct {
	nativeStartFunc
	onWait func(toolcontract.BoundOperation, string)
}

func (o nativeWaitObserver) BeforeNativeApprovalWait(_ context.Context, bound toolcontract.BoundOperation, checkpointID string) {
	o.onWait(bound, checkpointID)
}

// Preparation can read source bytes before the final producer is invoked.
// A human reply cannot preserve authority withdrawn during that wait.
func TestNativePreparationRechecksAuthorityAfterApproval(t *testing.T) {
	for _, name := range []string{"unchanged", "profile-withdrawn", "branch-unchanged", "branch-withdrawn", "frame-closed", "disclosure-unchanged", "disclosure-frame-closed"} {
		t.Run(name, func(t *testing.T) {
			parent, tc := frameFixture(t)
			disclose := name == "disclosure-unchanged" || name == "disclosure-frame-closed"
			withdraw := name == "profile-withdrawn" || name == "branch-withdrawn" || name == "frame-closed" || name == "disclosure-frame-closed"
			wantAsks := 1
			if disclose {
				wantAsks = 2
			}
			readRoot := tc.ActiveRootPath()
			branch := &preparationBranch{}
			retired := errors.New("fixture branch retired")
			if name == "branch-unchanged" || name == "branch-withdrawn" {
				tc.Source.WorkerBranchRoot = t.TempDir()
				readRoot = tc.Source.WorkerBranchRoot
				tc.Source.BranchWorkspace = branch
			}
			ctx := sandbox.WithSessionID(t.Context(), parent.SessionID)
			testutil.FailErr(t, "seed preparation source", os.WriteFile(filepath.Join(readRoot, "input"), []byte("source bytes"), 0600))
			classes, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
			testutil.FailErr(t, "read effect class", err)
			profile := sandbox.ToolProfile{ID: "fixture", CommandEffects: classes}
			boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{profile})
			boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "create policy store", err)
			overlayDir := filepath.Join(tc.ActiveRootPath(), ".paintedwolf")
			testutil.FailErr(t, "create overlay dir", os.MkdirAll(overlayDir, 0o755))
			testutil.FailErr(t, "require read review", os.WriteFile(filepath.Join(overlayDir, "approvals.yaml"), []byte("rules:\n  - category: tool\n    pattern: read\n    effect: ask\n"), 0o600))
			gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			executor := NewExecutor(NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate), tools.NewDefaultRegistry(), "fixture")
			definition := nativeDefinition(t, "read")
			surface, err := executor.Metadata.FreezeProgramSurface(ctx, platform.ToolFilter{ProfileID: "fixture"}, []toolcontract.OperationDefinition{definition})
			testutil.FailErr(t, "freeze initial profile", err)
			frameMemory := stageMemory(t, 64<<20)
			frame, err := FreezeProgramFrame(ctx, parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "cat input"}}, frameMemory)
			testutil.FailErr(t, "capture program", err)
			t.Cleanup(frame.Close)
			child := parent
			child.Identity.ExecutionID, child.Identity.ParentExecutionID = "child", parent.Identity.ExecutionID
			bound, err := toolcontract.BindOperation(definition, child, "cat", definition.Facts().Commands[0].Effects[0].Mode, nil)
			testutil.FailErr(t, "bind read", err)
			var preparedBytes, output bytes.Buffer
			asks, waits, records, preparations := 0, 0, 0, 0
			manager := &nativeRecorderReviewManager{invariantCheckpointMgr: invariantCheckpointMgr{status: hitl.DecisionStatusApproved, result: &hitl.DecisionResult{Approved: true}}}
			manager.onRequest = func(req hitl.CheckpointRequest) {
				asks++
				if asks > wantAsks || preparedBytes.Len() != 0 || records != 0 {
					t.Fatalf("review repeated or followed preparation: asks=%d want=%d preparations=%d bytes=%q records=%d", asks, wantAsks, preparations, preparedBytes.String(), records)
				}
				matched := false
				for _, rule := range req.ApprovalMatches {
					matched = matched || rule.Category == "tool" && rule.Pattern == "read"
				}
				if !matched {
					t.Fatal("read requirement absent from review")
				}
				if name == "frame-closed" || name == "disclosure-frame-closed" && asks == 2 {
					frame.Close()
				}
				if name == "profile-withdrawn" {
					profile.DenyTools = []string{"read"}
				}
				if name == "branch-withdrawn" {
					branch.err = retired
				}
			}
			executor.Approvals.SetCheckpointManager(ctx, manager, gate)
			t.Cleanup(func() {
				testutil.FailErr(t, "release egress resolver", executor.Approvals.ReleaseEgressResolver(context.Background()))
			})
			effect := NativeEffect{Operation: bound, Stage: toolcontract.ExecutionStage{ExecutionID: "child", OperationID: "read", Argv: []string{"cat", "input"}}, Arguments: map[string]any{"path": "input"}, Streams: commandprogram.Streams{Output: &output}}
			effect.PrepareReviewed = func(ctx context.Context, args map[string]any, actual tools.ToolContext) (PreparedNativeEffect, error) {
				preparations++
				if disclose && preparations == 1 {
					return PreparedNativeEffect{Operation: bound, DisclosedArgv: &commandprogram.ArgvReview{OperationID: "read", Command: "cat", Operands: []string{"input"}, PathTargets: []commandprogram.PathTarget{{Path: "input"}}}}, nil
				}
				paths, err := projectpaths.NewProgramPaths(ctx, boundary, actual, ".")
				if err != nil {
					return PreparedNativeEffect{}, err
				}
				path, err := paths.Bind(ctx, args["path"].(string), false)
				if err != nil {
					return PreparedNativeEffect{}, err
				}
				file, err := path.Open()
				if err != nil {
					return PreparedNativeEffect{}, err
				}
				defer file.Close()
				if _, err := io.Copy(&preparedBytes, file); err != nil {
					return PreparedNativeEffect{}, err
				}
				return PreparedNativeEffect{Operation: bound, InvokeOwner: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					_, err := io.Copy(streams.Output, bytes.NewReader(preparedBytes.Bytes()))
					return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, err
				}}, nil
			}
			owner := progresstest.New(t, parent.SessionID)
			progresstest.SeedRows(t, owner, parent.SessionID, progress.RowSpec{Label: "Inspect"})
			memory := stageMemory(t, 64<<20)
			observer := nativeWaitObserver{
				nativeStartFunc: func(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error {
					records++
					return nil
				},
				onWait: func(operation toolcontract.BoundOperation, checkpointID string) {
					waits++
					if operation.Invocation().Identity != child.Identity || checkpointID != "chk-invariant" || records != 0 {
						t.Fatalf("unexpected approval wait: %s for %v, after %d owner starts", checkpointID, operation.Invocation().Identity, records)
					}
				},
			}
			result, err := executor.InvokeNative(ctx, frame, surface, memory, nativeProgressFixture{owner}, observer, effect, tc)
			frame.Close()
			if asks != wantAsks || waits != 1 || memory.InUse().State != 0 || frameMemory.InUse().State != 0 {
				t.Fatalf("review or retention contract failed: asks=%d waits=%d", asks, waits)
			}
			// The cwd door projects binding errors into its own repair code.
			// Observe the live refusal at its owner rather than requiring a Go
			// error identity to survive that presentation boundary.
			if name == "branch-withdrawn" && branch.refused == 0 {
				t.Fatal("branch authority did not refuse after withdrawal")
			}
			if (name == "branch-unchanged" || name == "branch-withdrawn") && branch.checked == 0 {
				t.Fatal("worker branch authority was not consulted")
			}
			if withdraw {
				if err == nil || preparedBytes.Len() != 0 || output.Len() != 0 || records != 0 || result.OwnerInvoked {
					t.Fatalf("withdrawn operation read source: err=%v prepared=%q output=%q records=%d owner=%t", err, preparedBytes.String(), output.String(), records, result.OwnerInvoked)
				}
			} else {
				testutil.FailErr(t, "resume approved preparation", err)
				if preparations != wantAsks {
					t.Fatalf("preparation passes=%d want=%d", preparations, wantAsks)
				}
				if preparedBytes.String() != "source bytes" || output.String() != "source bytes" || records != 1 || !result.OwnerInvoked || !result.OutputPublishable {
					t.Fatalf("authorized preparation failed: prepared=%q output=%q records=%d result=%+v", preparedBytes.String(), output.String(), records, result)
				}
			}
		})
	}
}

// The branch owner supplies live metadata validation; the dispatch and file
// doors remain real, so this port changes authority without deleting the file.
type preparationBranch struct {
	err     error
	checked int
	refused int
}

func (b *preparationBranch) ValidateMeta(context.Context) error {
	b.checked++
	if b.err != nil {
		b.refused++
	}
	return b.err
}
func (*preparationBranch) EnsureParents(context.Context, string) error { return nil }

type domainOwnerFailure struct{ result toolcontract.ProducerResult }

func (domainOwnerFailure) Error() string                                 { return "domain failure" }
func (d domainOwnerFailure) ProducerResult() toolcontract.ProducerResult { return d.result }

// Every owner failure settles either as the result its owner stated or as a
// coded refusal. A failed write always states why; other operations keep the
// shell status their owners report.
func TestNativeOwnerFailuresSettleWithTheirOwnResultOrACode(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "0")
	t.Setenv("LYCAON_SANDBOX", "on")
	failed := toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectUnknown}
	domain := toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectAttempted}
	typed := &toolrejection.ToolReject{Code: policycode.CommandOperandInvalid}
	cases := []struct {
		name                string
		err                 error
		result              toolcontract.ProducerResult
		readCode, writeCode policycode.Code
	}{
		{"untyped", errors.New("owner store unavailable"), failed, policycode.Code{}, policycode.ToolOwnerFailed},
		{"wrapped untyped", fmt.Errorf("read source: %w", errors.New("store closed")), failed, policycode.Code{}, policycode.ToolOwnerFailed},
		{"confinement", fmt.Errorf("document core confinement: %w", confine.RequireApplied(false)), failed, policycode.ConfinementUnavailable, policycode.ConfinementUnavailable},
		{"typed refusal", typed, toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: typed.Code, EffectCertainty: toolcontract.EffectNone}, typed.Code, typed.Code},
		{"domain failure", domainOwnerFailure{domain}, domain, policycode.Code{}, policycode.Code{}},
		{"consumer closed", fmt.Errorf("write stdout: %w", commandprogram.ErrConsumerClosed), toolcontract.ProducerResult{Status: 141, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectAttempted}, policycode.Code{}, policycode.Code{}},
		{"interrupted", context.Canceled, toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, policycode.Code{}, policycode.Code{}},
	}
	for _, operation := range []struct {
		name   string
		writes bool
	}{{"read", false}, {"write", true}} {
		for _, tc := range cases {
			t.Run(operation.name+"/"+tc.name, func(t *testing.T) {
				want := tc.readCode
				if operation.writes {
					want = tc.writeCode
				}
				result, err := invokeFailingNativeOwner(t, operation.name, operation.writes, tc.result, tc.err)
				if want.IsZero() {
					if result.Producer != tc.result || !errors.Is(err, tc.err) {
						t.Fatalf("owner's own outcome was replaced: result=%+v err=%v", result.Producer, err)
					}
					return
				}
				reject := toolrejection.AsToolReject(err)
				if reject == nil || reject.Code != want || result.Producer.StopCode != want || result.Producer.Terminal != toolcontract.ProducerRefused {
					t.Fatalf("settled without its code: result=%+v err=%v", result.Producer, err)
				}
				if result.Producer.EffectCertainty != tc.result.EffectCertainty || result.OutputPublishable {
					t.Fatalf("refusal changed the owner's effect certainty: %+v", result)
				}
				var reason *linuxsandbox.Unavailability
				if errors.As(tc.err, &reason) && (reject.Data["confinement_unavailable"] != reason.Code || reject.Data["confinement_profile"] != reason.Profile || reject.Data["confinement_remedy"] != string(reason.Remedy)) {
					t.Fatalf("confinement refusal lost the platform reason: %+v", reject.Data)
				}
			})
		}
	}
}

// catalogBinding picks a catalog command and mode of the operation whose
// declared effects do or do not write.
func catalogBinding(t *testing.T, definition toolcontract.OperationDefinition, writes bool) (string, string) {
	t.Helper()
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	for _, command := range definition.Facts().Commands {
		for _, requirement := range command.Effects {
			effects, err := requirement.CommandEffects(nil)
			if err == nil && effects.Allows(mutation) == writes {
				return command.Name, requirement.Mode
			}
		}
	}
	t.Fatalf("%s declares no command with writes=%t", definition.Facts().Identity, writes)
	return "", ""
}

func invokeFailingNativeOwner(t *testing.T, operation string, writes bool, stated toolcontract.ProducerResult, failure error) (NativeInvocationResult, error) {
	t.Helper()
	parent, tc := frameFixture(t)
	classes, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{ID: "fixture", CommandEffects: classes}})
	executor := NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), tools.NewDefaultRegistry(), "fixture")
	definition := nativeDefinition(t, operation)
	surface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{ProfileID: "fixture"}, []toolcontract.OperationDefinition{definition})
	testutil.FailErr(t, "freeze profile", err)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "fixture"}}, stageMemory(t, 64<<20))
	testutil.FailErr(t, "freeze frame", err)
	t.Cleanup(frame.Close)
	child := parent
	child.Identity.ExecutionID, child.Identity.ParentExecutionID = "child", "parent"
	command, mode := catalogBinding(t, definition, writes)
	bound, err := toolcontract.BindOperation(definition, child, command, mode, nil)
	testutil.FailErr(t, "bind native operation", err)
	owner := progresstest.New(t, parent.SessionID)
	progresstest.SeedRows(t, owner, parent.SessionID, progress.RowSpec{Label: "Change the fixture"})
	effect := NativeEffect{Operation: bound, Stage: toolcontract.ExecutionStage{ExecutionID: "child", OperationID: operation, Argv: []string{command, "target"}}, Arguments: map[string]any{"path": "target"}, Streams: commandprogram.Streams{}}
	effect.PrepareReviewed = func(context.Context, map[string]any, tools.ToolContext) (PreparedNativeEffect, error) {
		return PreparedNativeEffect{Operation: bound, InvokeOwner: func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
			return stated, failure
		}}, nil
	}
	observer := nativeStartFunc(func(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error {
		return nil
	})
	result, err := executor.InvokeNative(t.Context(), frame, surface, stageMemory(t, 64<<20), nativeProgressFixture{owner}, observer, effect, tc)
	if !result.OwnerInvoked {
		t.Fatalf("owner was not reached: %+v %v", result, err)
	}
	return result, err
}

// An operation runs exactly where its scope admits it; an addressed-session
// operation called from a worker refuses with a code naming the operation.
func TestSessionScopeRefusalFollowsDeclaredScope(t *testing.T) {
	for _, scope := range []toolcontract.SessionScope{toolcontract.SessionScopeAny, toolcontract.SessionScopeWorkerChild, toolcontract.SessionScopeAddressed} {
		contract := toolcontract.Contract{SessionScope: scope}
		for _, workerChild := range []bool{false, true} {
			err := sessionScopeRefusal(contract, "git_checkout", workerChild)
			if admitted := contract.AdmitsSession(workerChild); admitted != (err == nil) {
				t.Fatalf("scope %q worker=%v: admitted=%v err=%v", scope, workerChild, admitted, err)
			}
			if err == nil {
				continue
			}
			rejected := toolrejection.AsToolReject(err)
			coded := rejected != nil && rejected.Code == policycode.OperationAddressedSessionOnly && rejected.Data["tool"] == "git_checkout"
			if coded != (scope == toolcontract.SessionScopeAddressed) {
				t.Fatalf("scope %q worker=%v: refusal %v", scope, workerChild, err)
			}
		}
	}
}

func TestInvokeNativeEvaluatesProjectRulesBeforeOwner(t *testing.T) {
	projectDenyCode := policycodetest.Declare(t, "PROJECT_DENY_WRITE")
	parent, tc := frameFixture(t)
	allEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	testutil.FailErr(t, "build effects", err)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{
		{ID: "fixture", CommandEffects: allEffects},
	})
	executor := NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), tools.NewDefaultRegistry(), "fixture")

	writeDef := nativeDefinition(t, "write")
	readDef := nativeDefinition(t, "read")
	surface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{ProfileID: "fixture"}, []toolcontract.OperationDefinition{writeDef, readDef})
	testutil.FailErr(t, "freeze program surface", err)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "printf x > out.txt"}}, stageMemory(t, 64<<20))
	testutil.FailErr(t, "freeze program frame", err)
	t.Cleanup(frame.Close)

	owner := progresstest.New(t, parent.SessionID)
	progresstest.SeedRows(t, owner, parent.SessionID, progress.RowSpec{Label: "Write"})

	child := parent
	child.Identity.ExecutionID = "child-write"
	child.Identity.ParentExecutionID = "parent"
	writeBound, err := toolcontract.BindPublication(writeDef, child, toolcontract.RedirectPublication, ">")
	testutil.FailErr(t, "bind redirect write", err)

	ownerInvoked := false
	seenIdentity := ""
	tc.Effects.EvaluateNativeRules = func(_ context.Context, bound toolcontract.BoundOperation, _ map[string]any) error {
		seenIdentity = bound.Definition().ReadOnlyFacts().Identity
		if bound.Definition().ReadOnlyFacts().Contract.Supports(toolcontract.CapabilityFileChange) {
			return toolrejection.RenderReject(&toolrejection.ToolReject{
				Code:         projectDenyCode,
				FailureClass: api.FailureClassPolicyRejection,
				Data:         map[string]any{"tool": seenIdentity, "reason": "blocked"},
			}, nil)
		}
		return nil
	}

	var stdout bytes.Buffer
	writeEffect := NativeEffect{
		Operation: writeBound,
		Stage:     toolcontract.ExecutionStage{ExecutionID: "child-write", OperationID: "write", Argv: []string{">", "out.txt"}},
		Arguments: map[string]any{"path": "out.txt", "content": "x"},
		Streams:   commandprogram.Streams{Output: &stdout},
		PrepareReviewed: func(context.Context, map[string]any, tools.ToolContext) (PreparedNativeEffect, error) {
			return PreparedNativeEffect{
				Operation: writeBound,
				InvokeOwner: func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
					ownerInvoked = true
					return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted}, nil
				},
			}, nil
		},
	}

	observer := nativeStartFunc(func(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error {
		return nil
	})
	res, err := executor.InvokeNative(t.Context(), frame, surface, stageMemory(t, 64<<20), nativeProgressFixture{owner}, observer, writeEffect, tc)
	if ownerInvoked {
		t.Fatal("project-denied native write invoked owner")
	}
	if seenIdentity != "write" {
		t.Fatalf("rule evaluator saw identity %q, want write", seenIdentity)
	}
	if tr := toolrejection.AsToolReject(err); tr == nil || tr.Code != projectDenyCode {
		t.Fatalf("InvokeNative err = %v, want PROJECT_DENY_WRITE", err)
	}
	if res.Producer.Terminal != toolcontract.ProducerRefused || res.Producer.StopCode != projectDenyCode || res.Producer.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("unexpected producer result: %+v", res.Producer)
	}

	// Non-mutating native read is allowed by the same rule evaluator.
	readChild := parent
	readChild.Identity.ExecutionID = "child-read"
	readChild.Identity.ParentExecutionID = "parent"
	readBound, err := toolcontract.BindOperation(readDef, readChild, "cat", readDef.Facts().Commands[0].Effects[0].Mode, nil)
	testutil.FailErr(t, "bind native read", err)
	readEffect := NativeEffect{
		Operation: readBound,
		Stage:     toolcontract.ExecutionStage{ExecutionID: "child-read", OperationID: "read", Argv: []string{"cat", "in.txt"}},
		Arguments: map[string]any{"path": "in.txt"},
		Streams:   commandprogram.Streams{Output: &stdout},
		PrepareReviewed: func(context.Context, map[string]any, tools.ToolContext) (PreparedNativeEffect, error) {
			return PreparedNativeEffect{
				Operation: readBound,
				InvokeOwner: func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
					ownerInvoked = true
					return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
				},
			}, nil
		},
	}
	res, err = executor.InvokeNative(t.Context(), frame, surface, stageMemory(t, 64<<20), nativeProgressFixture{owner}, observer, readEffect, tc)
	testutil.FailErr(t, "invoke allowed native read", err)
	if !ownerInvoked || seenIdentity != "read" || !res.OwnerInvoked {
		t.Fatalf("allowed native read did not reach owner: invoked=%v identity=%q res=%+v", ownerInvoked, seenIdentity, res)
	}
}
