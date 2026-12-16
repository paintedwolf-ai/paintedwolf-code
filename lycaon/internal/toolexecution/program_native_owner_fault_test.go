package toolexecution

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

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
	typed := &toolrejection.ToolReject{Code: "COMMAND_OPERAND_INVALID"}
	cases := []struct {
		name                string
		err                 error
		result              toolcontract.ProducerResult
		readCode, writeCode string
	}{
		{"untyped", errors.New("owner store unavailable"), failed, "", toolrejection.ToolOwnerFailedCode},
		{"wrapped untyped", fmt.Errorf("read source: %w", errors.New("store closed")), failed, "", toolrejection.ToolOwnerFailedCode},
		{"confinement", fmt.Errorf("document core confinement: %w", confine.RequireApplied(false)), failed, toolrejection.ConfinementUnavailableCode, toolrejection.ConfinementUnavailableCode},
		{"typed refusal", typed, toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerRefused, StopCode: typed.Code, EffectCertainty: toolcontract.NoEffect}, typed.Code, typed.Code},
		{"domain failure", domainOwnerFailure{domain}, domain, "", ""},
		{"interrupted", context.Canceled, toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, "", ""},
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
				if want == "" {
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
				if errors.As(tc.err, &reason) && (reject.Data["confinement_unavailable"] != reason.Code || reject.Data["confinement_profile"] != reason.Profile) {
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
