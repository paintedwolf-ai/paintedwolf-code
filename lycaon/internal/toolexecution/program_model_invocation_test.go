package toolexecution

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestProgramFrameRetainsActualModelArgumentsAndSharedLifetime(t *testing.T) {
	parent, tc := frameFixture(t)
	memory := stageMemory(t, 64<<20)
	submitted := map[string]any{"command": "cat 'original'", "progress_update": map[string]any{"replace": []any{map[string]any{"label": "Actual submitted work"}}}}
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: submitted}, memory)
	testutil.FailErr(t, "capture actual model invocation", err)
	defer frame.Close()
	submitted["command"] = "caller changed"
	submitted["progress_update"].(map[string]any)["replace"].([]any)[0].(map[string]any)["label"] = "caller changed"
	observed, err := frame.ModelInvocation(t.Context())
	testutil.FailErr(t, "observe submitted input", err)
	if observed.ToolName != "command" || observed.ToolCallID != tc.Identity.ToolCallID || observed.CanonicalArguments != `{"command":"cat 'original'","progress_update":{"replace":[{"label":"Actual submitted work"}]}}` || memory.InUse().State == 0 {
		t.Fatalf("actual model observation lost: %+v", observed)
	}
	copied := frame
	copied.Close()
	frame.Close()
	if memory.InUse().State != 0 {
		t.Fatal("frame did not release aggregate retention")
	}
	if _, err := frame.ModelInvocation(t.Context()); err == nil {
		t.Fatal("closed frame published submitted input")
	}
	if _, err := frame.ChildContext(t.Context(), nativeDefinition(t, "read"), parent, tc); err == nil {
		t.Fatal("closed frame admitted child")
	}
	if err := copied.validateHostContext(t.Context(), tc); err == nil {
		t.Fatal("copied closed frame remained usable")
	}
}

func TestProgramFrameModelCaptureRefusesBeforeRetention(t *testing.T) {
	parent, tc := frameFixture(t)
	memory := stageMemory(t, 64<<20)
	model := ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "true"}}
	fill := exhaustState(t, memory, 64<<20)
	if _, err := FreezeProgramFrame(t.Context(), parent, tc, model, memory); !stateRefusal(err) {
		t.Fatalf("admission refusal lost: %v", err)
	}
	fill()
	model.ToolName = "read"
	if _, err := FreezeProgramFrame(t.Context(), parent, tc, model, memory); err == nil {
		t.Fatal("fabricated outer tool admitted")
	}
	model.ToolName = "command"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := FreezeProgramFrame(ctx, parent, tc, model, memory); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled capture admitted")
	}
	if memory.InUse().State != 0 {
		t.Fatal("refused frame leaked state")
	}
	tc.Source.Roots = append(tc.Source.Roots, tc.Source.Roots[0])
	if _, err := FreezeProgramFrame(t.Context(), parent, tc, model, memory); err == nil || memory.InUse().State != 0 {
		t.Fatal("invalid addressed roots retained frame")
	}
}

func TestProgramFrameCloseWaitsForAdmittedUseBeforeClearingFacts(t *testing.T) {
	parent, tc := frameFixture(t)
	memory := stageMemory(t, 64<<20)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "true"}}, memory)
	testutil.FailErr(t, "capture frame", err)
	end, err := frame.beginUse()
	testutil.FailErr(t, "hold actual owner lifetime", err)
	closed := make(chan struct{})
	go func() { frame.Close(); close(closed) }()
	<-closed
	if memory.InUse().State == 0 || len(frame.lifetime.facts.roots) == 0 {
		t.Fatal("Close released facts during an admitted use")
	}
	if _, err := frame.beginUse(); err == nil {
		t.Fatal("Close admitted a new use")
	}
	end()
	end()
	if memory.InUse().State != 0 || frame.lifetime.facts.roots != nil || frame.lifetime.facts.parent.ActorID != "" || frame.lifetime.model.CanonicalArguments != "" {
		t.Fatal("drained frame retained unaccounted facts")
	}
}

func TestProgramPolicyObservationDefersIntrinsicRejectionUntilSettlement(t *testing.T) {
	parent, tc := frameFixture(t)
	memory := stageMemory(t, 64<<20)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "cat input"}}, memory)
	testutil.FailErr(t, "freeze actual command", err)
	defer frame.Close()
	baseline := memory.InUse().State
	ctx, observation, release, err := prepareProgramPolicyObservation(t.Context(), frame, memory, tc, nil)
	testutil.FailErr(t, "admit actual policy observation", err)
	if observation.submitted["command"] != "cat input" || memory.InUse().State <= baseline {
		t.Fatal("policy observation lost actual envelope or snapshot admission")
	}
	cause := &toolrejection.ToolReject{Code: policycode.SandboxReadPathDenied, Data: map[string]any{"path": "input"}}
	executor := NewExecutor(nil, nil, "fixture")
	if got := executor.Rejections.rejectBeforeInvoke(ctx, "read", "fixture", map[string]any{"path": "input"}, cause); got != cause { //nolint:errorlint // Receipt settlement requires the exact original error object, without wrapping.
		t.Fatal("native preinvoke rejection was rendered before receipt settlement")
	}
	if got := executor.Rejections.settleReject(ctx, "read", "fixture", map[string]any{"path": "input"}, cause); got != cause { //nolint:errorlint // Receipt settlement requires the exact original error object, without wrapping.
		t.Fatal("native owner rejection was rendered before receipt settlement")
	}
	release()
	if memory.InUse().State != baseline {
		t.Fatal("policy observation lease leaked")
	}
	tc.Identity.ToolCallID = "another-model-call"
	if _, _, err := programModelArguments(t.Context(), frame, memory, tc); err == nil || memory.InUse().State != baseline {
		t.Fatal("wrong model call received observation or retained state")
	}
}

func TestProgramFrameRetainsSupplementalFactsOnCapturedLedger(t *testing.T) {
	parent, tc := frameFixture(t)
	memory := stageMemory(t, 64<<20)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "true"}}, memory)
	testutil.FailErr(t, "capture retained ledger", err)
	defer frame.Close()
	end, err := frame.beginUse()
	testutil.FailErr(t, "hold copy lifetime", err)
	defer end()
	baseline := memory.InUse().State
	testutil.FailErr(t, "retain frozen feedback copy", frame.retainProgramFacts(t.Context(), 4096))
	if memory.InUse().State != baseline+4096 {
		t.Fatal("facts used an independent ledger or released early")
	}
	fill := exhaustState(t, memory, 64<<20)
	if err := frame.retainProgramFacts(t.Context(), 1); !stateRefusal(err) {
		t.Fatal("captured ledger refusal lost")
	}
	fill()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := frame.retainProgramFacts(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled retained copy admitted")
	}
	if memory.InUse().State != baseline+4096 {
		t.Fatal("refused facts changed existing reservations")
	}
	frame.Close()
	if memory.InUse().State != baseline+4096 {
		t.Fatal("Close released frozen copy before active use completed")
	}
	end()
	if memory.InUse().State != 0 || frame.lifetime.admission != nil {
		t.Fatal("frame retained facts or allocator after Close")
	}
	if err := frame.retainProgramFacts(t.Context(), 1); err == nil {
		t.Fatal("closed frame retained new facts")
	}
}

func TestVerifyProgramFrameRetainsSelectedCheckInvocation(t *testing.T) {
	parent, tc := frameFixture(t)
	memory := stageMemory(t, 64<<20)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "verify", Arguments: map[string]any{}}, memory)
	testutil.FailErr(t, "capture selected-check invocation", err)
	defer frame.Close()
	model, err := frame.ModelInvocation(t.Context())
	testutil.FailErr(t, "observe selected-check invocation", err)
	if model.ToolName != "verify" || model.CanonicalArguments != "{}" {
		t.Fatalf("model invocation=%+v", model)
	}
	_, observation, release, err := prepareProgramPolicyObservation(t.Context(), frame, memory, tc, nil)
	testutil.FailErr(t, "observe verify policy", err)
	defer release()
	if len(observation.submitted) != 0 {
		t.Fatalf("policy received generated arguments: %+v", observation.submitted)
	}
}
