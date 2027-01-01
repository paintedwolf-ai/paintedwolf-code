package contract

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

// collectCommandProgramWitnesses runs the refusals that a command program
// meets before any of its steps start.
func collectCommandProgramWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var out refusalWitnesses

	fixture := programtest.New(t, programtest.Options{})
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool {
		return name != commandprogram.CheckCommand
	}))
	_, err := fixture.Call(t, ctx, commandprogram.CheckCommand)
	out.record(t, "check_without_subject_where_checks_may_not_run", err, policycode.CommandEffectNotAllowed.String(),
		rejectinventory.MethodIdentity(toolreach.Request{}, "ProgramMode"),
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/tools/native/command.undeclaredCheck", Target: rejectCarrier})

	out.record(t, "managed_write_with_a_denied_edit", deniedManagedWrite(t), policycode.CommandOperationNotAllowed.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.NativeEffect.ManagedWrite",
		rejectinventory.Source{Function: executionPackage + ".checkManagedWriteLegacyDenials", Target: rejectCarrier})
	return out
}

// deniedManagedWrite sends a managed secret write through native admission for
// a profile that denies the edit tool, and returns the refusal.
func deniedManagedWrite(t *testing.T) error {
	t.Helper()
	const profile = "deny-edit"
	effects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	contractcheck.FailErr(t, "compile profile effects", err)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true},
		[]sandbox.ToolProfile{{ID: profile, CommandEffects: effects, DenyTools: []string{"edit"}}})
	executor := toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), tools.NewDefaultRegistry(), profile)
	contract, ok := toolcontract.Lookup("write")
	if !ok {
		t.Fatal("write contract missing")
	}
	definition, err := toolcontract.ToolOperation("write", []byte(`{"type":"object"}`), contract)
	contractcheck.FailErr(t, "compile write operation", err)
	surface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{ProfileID: profile}, []toolcontract.OperationDefinition{definition})
	contractcheck.FailErr(t, "freeze program surface", err)
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	contractcheck.FailErr(t, "read program memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	contractcheck.FailErr(t, "make program memory", err)

	parent := toolcontract.OperationInvocation{
		Kind: toolcontract.ProgramChildInvocation, Identity: toolcontract.ExecutionIdentity{ProgramID: "p", NodeID: "n", ExecutionID: "parent"},
		ActorID: "principal", SessionID: "session", Scope: toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
		SourceUnitID: "source", Span: toolcontract.SourceSpan{EndByte: 1, Line: 1, Column: 1}, CatalogDigest: toolcontract.LanguageCatalogDigest(),
	}
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session", ToolCallID: "call", Agent: profile}}
	frame, err := toolexecution.FreezeProgramFrame(t.Context(), parent, tc,
		toolexecution.ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "fixture"}}, memory)
	contractcheck.FailErr(t, "freeze program frame", err)
	defer frame.Close()
	child := parent
	child.Identity.ExecutionID, child.Identity.ParentExecutionID = "child", "parent"
	form := definition.Facts().Commands[0]
	bound, err := toolcontract.BindOperation(definition, child, form.Name, form.Effects[0].Mode, nil)
	contractcheck.FailErr(t, "bind write operation", err)

	_, err = executor.InvokeNative(t.Context(), frame, surface, memory, nil, unreachedOwner{t}, toolexecution.NativeEffect{
		Operation:    bound,
		ManagedWrite: &tools.FileSecretWriteRequest{Command: "sed", LegacyDeniedTools: []string{"edit"}},
		PrepareReviewed: func(context.Context, map[string]any, tools.ToolContext) (toolexecution.PreparedNativeEffect, error) {
			t.Error("a denied managed write was prepared")
			return toolexecution.PreparedNativeEffect{}, nil
		},
	}, tc)
	return err
}

// unreachedOwner fails the test when admission lets the refused write go on.
type unreachedOwner struct{ t *testing.T }

func (o unreachedOwner) BeforeNativeOwner(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error {
	o.t.Error("a denied managed write reached its owner")
	return nil
}

func (o unreachedOwner) BeforeNativeApprovalWait(context.Context, toolcontract.BoundOperation, string) {
	o.t.Error("a denied managed write reached approval")
}
