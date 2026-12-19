package toolexecution

import (
	"bytes"
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInvokeNativeEvaluatesProjectRulesBeforeOwner(t *testing.T) {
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
				Code:         "PROJECT_DENY_WRITE",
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
	if tr := toolrejection.AsToolReject(err); tr == nil || tr.Code != "PROJECT_DENY_WRITE" {
		t.Fatalf("InvokeNative err = %v, want PROJECT_DENY_WRITE", err)
	}
	if res.Producer.Terminal != toolcontract.ProducerRefused || res.Producer.StopCode != "PROJECT_DENY_WRITE" || res.Producer.EffectCertainty != toolcontract.NoEffect {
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
					return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.NoEffect}, nil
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
