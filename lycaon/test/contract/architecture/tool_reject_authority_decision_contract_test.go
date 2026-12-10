package contract

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/platform"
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

// collectRequestTimeAuthorityWitnesses executes the owning production admission
// boundaries and records real rejectinventory.Witness entries from the actual
// returned *toolrejection.ToolReject values.
func collectRequestTimeAuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var out []rejectinventory.Witness

	// 1. Control-plane read_path and write_root admission (ValidateCapabilityPathAuthority).
	stateRoot, err := configdir.Root()
	contractcheck.FailErr(t, "resolve control-plane configdir root", err)
	controlPlaneFile := filepath.Join(stateRoot, "secrets", "vault.db")

	readRej := tools.ValidateCapabilityPathAuthority(map[string]any{
		"capability_request": map[string]any{"read_path": []any{controlPlaneFile}},
	}, "/tmp/fixture-scratch", "/tmp/fixture-output")
	if readRej == nil || readRej.Code != isolation.CodeControlPlaneDenied {
		t.Fatalf("ValidateCapabilityPathAuthority read_path = %+v, want %s", readRej, isolation.CodeControlPlaneDenied)
	}
	out = append(out, rejectinventory.Witness{
		Tool: "command", Recipient: "coordinator", State: "control_plane_read_path",
		Decision: rejectinventory.DecisionIdentity(confine.ControlPlanePathDenied),
		Code:     readRej.Code,
	})

	writeRej := tools.ValidateCapabilityPathAuthority(map[string]any{
		"capability_request": map[string]any{"write_root": []any{controlPlaneFile}},
	}, "/tmp/fixture-scratch", "/tmp/fixture-output")
	if writeRej == nil || writeRej.Code != isolation.CodeControlPlaneDenied {
		t.Fatalf("ValidateCapabilityPathAuthority write_root = %+v, want %s", writeRej, isolation.CodeControlPlaneDenied)
	}
	out = append(out, rejectinventory.Witness{
		Tool: "command", Recipient: "coordinator", State: "control_plane_write_root",
		Decision: rejectinventory.DecisionIdentity(confine.ControlPlaneWriteRootDenied),
		Code:     writeRej.Code,
	})

	// 2. Command-program effect, form, and operation admission (ProgramSurface).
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
	rewriteOp := loadOp("code_rewrite")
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
		[]toolcontract.OperationDefinition{readOp, writeOp, rewriteOp},
	)
	contractcheck.FailErr(t, "freeze explore_readonly program surface", err)

	readCmd := readOp.Facts().Commands[0].Name
	writeCmd := writeOp.Facts().Commands[0].Name
	writeMode := writeOp.Facts().Commands[0].Effects[0].Mode
	rewriteCmd := rewriteOp.Facts().Commands[0].Name
	rewriteMode := rewriteOp.Facts().Commands[0].Effects[0].Mode

	recordReject := func(state, wantCode, decision string, err error) {
		t.Helper()
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej == nil || rej.Code != wantCode {
			t.Fatalf("%s: expected *toolrejection.ToolReject(%s), got %v", state, wantCode, err)
		}
		out = append(out, rejectinventory.Witness{
			Tool: "command", Recipient: "worker:explore_readonly", State: state,
			Decision: decision, Code: rej.Code,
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
	)
	// ValidateOperation: mutating effect on read-only narrowed surface -> COMMAND_EFFECT_NOT_ALLOWED.
	writeBound, err := toolcontract.BindOperation(writeOp, inv, writeCmd, writeMode, nil)
	contractcheck.FailErr(t, "bind write operation", err)
	recordReject(
		"validate_operation_effect_denied",
		"COMMAND_EFFECT_NOT_ALLOWED",
		rejectinventory.MethodIdentity(toolcontract.CommandEffects(0), "Allows"),
		readOnlyImplSurface.ValidateOperation(writeBound),
	)
	// ValidateBound & ValidateOperation: denied operation (code_rewrite on
	// explore_readonly) -> COMMAND_OPERATION_NOT_ALLOWED.
	recordReject(
		"validate_bound_operation_denied",
		"COMMAND_OPERATION_NOT_ALLOWED",
		rejectinventory.MethodIdentity(toolcontract.OperationDefinition{}, "ReadOnlyFacts"),
		surface.ValidateBound(rewriteOp, inv, rewriteCmd, rewriteMode, nil),
	)
	rewriteBound, err := toolcontract.BindOperation(rewriteOp, inv, rewriteCmd, rewriteMode, nil)
	contractcheck.FailErr(t, "bind code_rewrite operation", err)
	recordReject(
		"validate_operation_denied",
		"COMMAND_OPERATION_NOT_ALLOWED",
		rejectinventory.MethodIdentity(toolcontract.OperationDefinition{}, "ReadOnlyFacts"),
		surface.ValidateOperation(rewriteBound),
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
		if reject == nil || reject.Code != isolation.CodeControlPlaneDenied {
			t.Fatalf("reviewed credential file: %v", err)
		}
		out = append(out, rejectinventory.Witness{Code: reject.Code,
			Decision: "field github.com/lycaon/lycaon/internal/tools.InvocationEffects.CredentialFiles"})
	})
	return out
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
	for _, suite := range authorityWitnessSuites() {
		t.Run(suite.name, func(t *testing.T) {
			group := suite.collect(t)
			for _, src := range suite.sources {
				if err := src.Verify(inv, group); err != nil {
					t.Error(err)
				}
			}
			witnesses = append(witnesses, group...)
		})
	}
	for _, f := range rejectinventory.UnwitnessedDecisions(inv, witnesses) {
		t.Errorf("unwitnessed authority refusal: %s", f)
	}
}

type authorityWitnessSuite struct {
	name    string
	collect func(*testing.T) []rejectinventory.Witness
	sources []rejectinventory.Source
}

// Shared decisions across admission boundaries retain independent per-owner
// evidence. Their sources are resolved by typed function and refusing call.
func authorityWitnessSuites() []authorityWitnessSuite {
	const execution = "github.com/lycaon/lycaon/internal/toolexecution."
	const carrier = "github.com/lycaon/lycaon/internal/toolrejection.ToolReject"
	const checkpoint = execution + "isolationCheckpointReject"
	const pathPreflight = execution + "pathPreflightReject"
	direct := rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "preflightDirectIPCapability")
	awaitDirect := rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "awaitDirectIPCapability")
	process := rejectinventory.MethodIdentity((*toolexecution.ProcessAuthority)(nil), "reviewExecutionCapabilities")
	awaitProcess := rejectinventory.MethodIdentity((*toolexecution.ProcessAuthority)(nil), "awaitExecutionCapability")
	root := rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "reviewWriteRoot")
	socket := rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "preflightSocketCapability")
	return []authorityWitnessSuite{
		{"dispatch", collectBatchDispatchWitnesses, nil},
		{"posture", collectPostureRuleWitnesses, nil},
		{"request", collectRequestTimeAuthorityWitnesses, nil},
		{"capability", collectExpandedCapabilityAuthorityWitnesses, nil},
		{"socket admission", collectBatch3AuthorityWitnesses, nil},
		{"redirect", collectBatch4AuthorityWitnesses, []rejectinventory.Source{
			{Function: root, Target: carrier, Code: isolation.CodeApprovalUnavailable},
			{Function: root, Target: pathPreflight, Code: isolation.CodeWriteRootDenied},
			{Function: pathPreflight, Target: carrier, Code: isolation.CodeApprovalUnavailable},
		}},
		{"effects", collectBatch5AuthorityWitnesses, nil},
		{"approval", collectBatch6AuthorityWitnesses, []rejectinventory.Source{
			{Function: direct, Target: carrier, Code: isolation.CodeSocksProxyInvalid},
			{Function: process, Target: carrier, Code: isolation.CodeApprovalUnavailable},
			{Function: awaitProcess, Target: checkpoint, Code: isolation.CodeExecutionCapabilityDenied},
			{Function: checkpoint, Target: carrier, Code: isolation.CodeApprovalUnavailable},
		}},
		{"direct network", collectBatch7AuthorityWitnesses, []rejectinventory.Source{
			{Function: direct, Target: carrier, Code: isolation.CodeDirectIPAuthorizationChanged},
			{Function: awaitDirect, Target: checkpoint, Code: isolation.CodeDirectIPDenied},
		}},
		{"execution boundary", collectBatch8AuthorityWitnesses, []rejectinventory.Source{
			{Function: process, Target: carrier, Code: isolation.CodeExecutionBoundaryUnavailable},
		}},
		{"socket authorization", collectBatch9AuthorityWitnesses, []rejectinventory.Source{
			{Function: socket, Target: carrier, Code: isolation.CodeSocketPathChanged},
		}},
	}
}
