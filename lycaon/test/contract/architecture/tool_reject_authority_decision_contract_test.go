package contract

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

const executionPackage = "github.com/lycaon/lycaon/internal/toolexecution"
const rejectCarrier = "github.com/lycaon/lycaon/internal/toolrejection.ToolReject"

type refusalWitnesses []rejectinventory.Witness

func (w *refusalWitnesses) record(t *testing.T, state string, err error, wantCode, decision string, sources ...rejectinventory.Source) {
	t.Helper()
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject == nil || reject.Code.String() != wantCode {
		t.Fatalf("%s: expected ToolReject(%s), got %v", state, wantCode, err)
	}
	*w = append(*w, rejectinventory.Witness{State: state, Code: reject.Code.String(), Decision: decision, Sources: sources})
}

// collectRequestTimeAuthorityWitnesses executes the owning production admission
// boundaries and records real rejectinventory.Witness entries from the actual
// returned *toolrejection.ToolReject values.
func collectRequestTimeAuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var out []rejectinventory.Witness

	stateRoot, err := configdir.Root()
	contractcheck.FailErr(t, "resolve control-plane configdir root", err)
	controlPlaneFile := filepath.Join(stateRoot, "secrets", "vault.db")

	readRej := tools.ValidateCapabilityPathAuthority(map[string]any{
		"capability_request": map[string]any{"read_path": []any{controlPlaneFile}},
	}, "/tmp/fixture-scratch", "/tmp/fixture-output")
	if readRej == nil || readRej.Code != policycode.SandboxControlPlaneDenied {
		t.Fatalf("ValidateCapabilityPathAuthority read_path = %+v, want %s", readRej, policycode.SandboxControlPlaneDenied.String())
	}
	out = append(out, rejectinventory.Witness{
		Tool: "command", Recipient: "coordinator", State: "control_plane_read_path",
		Sources:  []rejectinventory.Source{{Function: rejectinventory.DecisionIdentity(tools.ValidateCapabilityPathAuthority), Target: rejectCarrier}},
		Decision: rejectinventory.DecisionIdentity(confine.ControlPlanePathDenied),
		Code:     readRej.Code.String(),
	})

	writeRej := tools.ValidateCapabilityPathAuthority(map[string]any{
		"capability_request": map[string]any{"write_root": []any{controlPlaneFile}},
	}, "/tmp/fixture-scratch", "/tmp/fixture-output")
	if writeRej == nil || writeRej.Code != policycode.SandboxControlPlaneDenied {
		t.Fatalf("ValidateCapabilityPathAuthority write_root = %+v, want %s", writeRej, policycode.SandboxControlPlaneDenied.String())
	}
	out = append(out, rejectinventory.Witness{
		Tool: "command", Recipient: "coordinator", State: "control_plane_write_root",
		Decision: rejectinventory.DecisionIdentity(confine.ControlPlaneWriteRootDenied),
		Code:     writeRej.Code.String(),
	})

	t.Cleanup(hoststate.HoldAuthorityMemos())
	overlays, err := hoststate.DiscoverPackOverlays(t.Context())
	contractcheck.FailErr(t, "discover stock overlay", err)
	_, exec, _, err := hoststate.RegistryAndExecutorForOverlay(
		overlays[0], api.SessionPostureSpec, true, true, false, hoststate.MCPNone,
	)
	contractcheck.FailErr(t, "build stock spec executor", err)

	loadOp := func(name string) toolcontract.OperationDefinition {
		t.Helper()
		contract, ok := toolcontract.Lookup(name)
		if !ok {
			t.Fatalf("toolcontract.Lookup(%q) not found", name)
		}
		op, opErr := toolcontract.ToolOperation(name, []byte(`{"type":"object"}`), contract)
		contractcheck.FailErr(t, "toolcontract.ToolOperation "+name, opErr)
		return op
	}
	readOp := loadOp("read")
	writeOp := loadOp("write")
	deleteOp := loadOp("delete")
	inv := toolcontract.OperationInvocation{
		Kind:          toolcontract.ProgramChildInvocation,
		Identity:      toolcontract.ExecutionIdentity{ProgramID: "p", NodeID: "n", ExecutionID: "e"},
		ActorID:       "principal",
		SessionID:     "sess",
		Scope:         toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
		SourceUnitID:  "src",
		Span:          toolcontract.SourceSpan{StartByte: 1, EndByte: 4, Line: 1, Column: 1},
		CatalogDigest: toolcontract.LanguageCatalogDigest(),
	}
	surface, err := exec.Metadata.FreezeProgramSurface(
		t.Context(),
		platform.ToolFilter{ProfileID: "explore_readonly", ProjectRootCount: 1},
		[]toolcontract.OperationDefinition{readOp, writeOp, deleteOp},
	)
	contractcheck.FailErr(t, "freeze explore_readonly program surface", err)

	readCmd := readOp.Facts().Commands[0].Name
	writeCmd := writeOp.Facts().Commands[0].Name
	writeMode := writeOp.Facts().Commands[0].Effects[0].Mode
	deleteCmd := deleteOp.Facts().Commands[0].Name
	deleteMode := deleteOp.Facts().Commands[0].Effects[0].Mode

	recordReject := func(state, wantCode, decision string, err error, sources ...rejectinventory.Source) {
		t.Helper()
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej == nil || rej.Code.String() != wantCode {
			t.Fatalf("%s: expected *toolrejection.ToolReject(%s), got %v", state, wantCode, err)
		}
		out = append(out, rejectinventory.Witness{
			Tool: "command", Recipient: "worker:explore_readonly", State: state,
			Decision: decision, Code: rej.Code.String(), Sources: sources,
		})
	}

	_, implExec, _, err := hoststate.RegistryAndExecutorForOverlay(
		overlays[0], api.SessionPostureBuild, false, true, false, hoststate.MCPNone,
	)
	contractcheck.FailErr(t, "build stock build executor", err)
	implSurface, err := implExec.Metadata.FreezeProgramSurface(
		t.Context(),
		platform.ToolFilter{ProfileID: "implement", ProjectRootCount: 1},
		[]toolcontract.OperationDefinition{readOp, writeOp},
	)
	contractcheck.FailErr(t, "freeze implement program surface", err)
	readOnlyImplSurface := implSurface.ReadOnly()

	// ValidateBound: unsupported native form on an admitted operation -> COMMAND_NATIVE_FORM_UNSUPPORTED.
	recordReject(
		"validate_bound_unsupported_form",
		"COMMAND_NATIVE_FORM_UNSUPPORTED",
		rejectinventory.DecisionIdentity(toolcontract.BindOperation),
		surface.ValidateBound(readOp, inv, readCmd, "invented-mode", nil),
	)
	// ValidateBound: mutating effect on read-only narrowed surface -> COMMAND_EFFECT_NOT_ALLOWED.
	recordReject(
		"validate_bound_effect_denied",
		"COMMAND_EFFECT_NOT_ALLOWED",
		rejectinventory.MethodIdentity(commandprogram.OfferedOperations{}, "Validate"),
		readOnlyImplSurface.ValidateBound(writeOp, inv, writeCmd, writeMode, nil),
		rejectinventory.Source{Function: "(github.com/lycaon/lycaon/internal/toolexecution.ProgramSurface).ValidateBound", Target: "(github.com/lycaon/lycaon/internal/toolexecution.ProgramSurface).boundEffectReject"},
	)
	// ValidateOperation: mutating effect on read-only narrowed surface -> COMMAND_EFFECT_NOT_ALLOWED.
	writeBound, err := toolcontract.BindOperation(writeOp, inv, writeCmd, writeMode, nil)
	contractcheck.FailErr(t, "bind write operation", err)
	recordReject(
		"validate_operation_effect_denied",
		"COMMAND_EFFECT_NOT_ALLOWED",
		rejectinventory.MethodIdentity(toolcontract.CommandEffects(0), "Allows"),
		readOnlyImplSurface.ValidateOperation(writeBound),
		rejectinventory.Source{Function: "(github.com/lycaon/lycaon/internal/toolexecution.ProgramSurface).ValidateOperation", Target: "(github.com/lycaon/lycaon/internal/toolexecution.ProgramSurface).boundEffectReject"},
	)
	// InvokeNative: a managed write whose separate tool denial cannot be read
	// is refused before its owner -> COMMAND_OPERATION_NOT_ALLOWED.
	recordReject(
		"invoke_native_managed_write_denial",
		"COMMAND_OPERATION_NOT_ALLOWED",
		"field github.com/lycaon/lycaon/internal/toolexecution.NativeEffect.ManagedWrite",
		invokeManagedWriteWithoutPolicy(t, implSurface, inv, writeBound),
		rejectinventory.Source{Function: executionPackage + ".checkManagedWriteLegacyDenials", Target: rejectCarrier},
	)
	// ValidateBound & ValidateOperation: denied operation (delete on
	// explore_readonly) -> COMMAND_OPERATION_NOT_ALLOWED.
	recordReject(
		"validate_bound_operation_denied",
		"COMMAND_OPERATION_NOT_ALLOWED",
		rejectinventory.MethodIdentity(toolcontract.OperationDefinition{}, "ReadOnlyFacts"),
		surface.ValidateBound(deleteOp, inv, deleteCmd, deleteMode, nil),
		rejectinventory.Source{Function: "(github.com/lycaon/lycaon/internal/toolexecution.ProgramSurface).ValidateBound", Target: "(github.com/lycaon/lycaon/internal/toolexecution.ProgramSurface).profileReject"},
	)
	deleteBound, err := toolcontract.BindOperation(deleteOp, inv, deleteCmd, deleteMode, nil)
	contractcheck.FailErr(t, "bind delete operation", err)
	recordReject(
		"validate_operation_denied",
		"COMMAND_OPERATION_NOT_ALLOWED",
		rejectinventory.MethodIdentity(toolcontract.OperationDefinition{}, "ReadOnlyFacts"),
		surface.ValidateOperation(deleteBound),
		rejectinventory.Source{Function: "(github.com/lycaon/lycaon/internal/toolexecution.ProgramSurface).ValidateOperation", Target: "(github.com/lycaon/lycaon/internal/toolexecution.ProgramSurface).boundEffectReject"},
	)

	t.Run("reviewed credential file", func(t *testing.T) {
		state := t.TempDir()
		t.Setenv("LYCAON_CONFIG_DIR", state)
		path := filepath.Join(state, ".env")
		contractcheck.FailErr(t, "create empty fixture", os.WriteFile(path, nil, 0o600))
		binding, err := confine.CaptureControlPlaneAccess(path, confine.AccessRead, confine.ControlPlaneAccessScope{})
		contractcheck.FailErr(t, "capture synthetic state entry", err)
		bound, err := toolcontract.BindOperation(readOp, inv, "cat", readOp.Facts().Commands[0].Effects[0].Mode, nil)
		contractcheck.FailErr(t, "bind native reader", err)
		tc := tools.ToolContext{
			Identity:   tools.InvocationIdentity{ProjectID: "fixture", SessionID: "session", ToolCallID: "read"},
			Invocation: tools.Invocation{NativeOperation: &bound},
		}
		permit, err := confine.NewControlPlanePermit(binding, tc.NativeControlPlaneReadIdentity())
		contractcheck.FailErr(t, "install reviewed read permit", err)
		tc.Files.ControlPlanePermits = []*confine.ControlPlanePermit{permit}
		tc.Effects.CredentialFiles = struct{ tools.CredentialFiles }{}
		_, handled, err := (native.ExecutionRevisions{}).OpenReviewedNativeStream(t.Context(), tc, path, 128)
		if !handled {
			t.Fatal("native reader did not handle its reviewed entry")
		}
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.SandboxControlPlaneDenied {
			t.Fatalf("reviewed credential file: %v", err)
		}
		out = append(out, rejectinventory.Witness{Code: reject.Code.String(),
			Decision: "field github.com/lycaon/lycaon/internal/tools.InvocationEffects.CredentialFiles"})
	})
	return out
}

type unreachedNativeOwner struct{ t *testing.T }

func (o unreachedNativeOwner) BeforeNativeOwner(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error {
	o.t.Error("refused managed write reached its owner")
	return nil
}

func (o unreachedNativeOwner) BeforeNativeApprovalWait(context.Context, toolcontract.BoundOperation, string) {
	o.t.Error("refused managed write asked for approval")
}

// invokeManagedWriteWithoutPolicy admits a managed write through an executor
// that has no tool policy, so an explicit tool denial cannot be ruled out.
func invokeManagedWriteWithoutPolicy(t *testing.T, surface toolexecution.ProgramSurface, parent toolcontract.OperationInvocation, bound toolcontract.BoundOperation) error {
	t.Helper()
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	contractcheck.FailErr(t, "catalog memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	contractcheck.FailErr(t, "program memory", err)
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: parent.SessionID, ToolCallID: "managed-write", Agent: "implement"}}
	frame, err := toolexecution.FreezeProgramFrame(t.Context(), parent, tc, toolexecution.ProgramModelInvocation{
		ToolName: "command", Arguments: map[string]any{"command": "sed -i s/a/b/ app.env"},
	}, memory)
	contractcheck.FailErr(t, "freeze program frame", err)
	defer frame.Close()
	_, err = toolexecution.NewExecutor(nil, tools.NewDefaultRegistry(), "implement").InvokeNative(
		t.Context(), frame, surface, memory, nil, unreachedNativeOwner{t}, toolexecution.NativeEffect{
			Operation:    bound,
			ManagedWrite: &tools.FileSecretWriteRequest{Command: "sed", LegacyDeniedTools: []string{"edit"}},
			PrepareReviewed: func(context.Context, map[string]any, tools.ToolContext) (toolexecution.PreparedNativeEffect, error) {
				t.Error("refused managed write was prepared")
				return toolexecution.PreparedNativeEffect{}, nil
			},
		}, tc)
	return err
}

// Every structured authority refusal (an isolation outcome or a policy or
// isolation failure class) names, on each route to it, the conditions that
// control it and a typed producer for each of their inputs.
func TestAuthorityRefusalDecisionsResolve(t *testing.T) {
	t.Parallel()
	inv := scanToolRejectEmission(t)
	authority := 0
	var unresolved []string
	for _, site := range inv.Sites {
		if !site.Authority {
			continue
		}
		authority++
		if len(site.Decisions) == 0 {
			unresolved = append(unresolved, fmt.Sprintf("%s in %s %v: no decision route", site.Location(), site.Func, site.Codes))
		}
		for _, route := range site.Decisions {
			for _, in := range route.Inputs {
				if !in.Resolved {
					unresolved = append(unresolved, fmt.Sprintf("%s in %s %v: route %s:%d input %s (%s)",
						site.Location(), site.Func, site.Codes, route.Rel, route.Line, in.Expr, in.Producer))
				}
			}
		}
	}
	if authority == 0 {
		t.Fatal("inventory found no structured authority refusals")
	}
	for _, u := range unresolved {
		t.Errorf("unresolved authority decision: %s", u)
	}
}

// TestAuthorityRefusalSitesHaveExecutableWitnesses matches every scanned
// authority emission to a runtime witness by code and typed decision producer.
func TestAuthorityRefusalSitesHaveExecutableWitnesses(t *testing.T) {
	inv := scanToolRejectEmission(t)
	var witnesses []rejectinventory.Witness
	for _, suite := range []struct {
		name string
		run  func(*testing.T) []rejectinventory.Witness
	}{
		{"dispatch", collectBatchDispatchWitnesses},
		{"posture", collectPostureRuleWitnesses},
		{"request", collectRequestTimeAuthorityWitnesses},
		{"capability", collectExpandedCapabilityAuthorityWitnesses},
		{"socket admission", collectBatch3AuthorityWitnesses},
		{"redirect", collectBatch4AuthorityWitnesses},
		{"effects", collectBatch5AuthorityWitnesses},
		{"approval", collectBatch6AuthorityWitnesses},
		{"direct network", collectBatch7AuthorityWitnesses},
		{"execution boundary", collectBatch8AuthorityWitnesses},
		{"socket authorization", collectBatch9AuthorityWitnesses},
	} {
		t.Run(suite.name, func(t *testing.T) {
			observed := suite.run(t)
			if len(observed) == 0 {
				t.Fatal("no authority witnesses collected")
			}
			witnesses = append(witnesses, observed...)
		})
	}
	for _, f := range rejectinventory.UnwitnessedDecisions(inv, witnesses) {
		t.Errorf("unwitnessed authority refusal: %s", f)
	}
}
