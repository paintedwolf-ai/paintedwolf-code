package contract

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

// requestTimeAuthorityScope selects the core request-time command-program and
// capability-path admission refusal sites whose executable witnesses are
// enforced on every ordinary contract run.
func requestTimeAuthorityScope(site rejectinventory.Site) bool {
	return site.Rel == "internal/toolexecution/program_effect_admission.go" ||
		site.Rel == "internal/tools/capability_path_authority.go"
}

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

	return out
}

// Every structured authority refusal (an isolation outcome or a policy or
// isolation failure class) names, on each route to it, the conditions that
// control it and a typed producer for each of their inputs. Every site in the
// enforced request-time admission scope must also be reached by an executable
// witness from the owning production boundary.
func TestAuthorityRefusalDecisionsResolve(t *testing.T) {
	t.Parallel()
	inv := scanToolRejectEmission(t)
	authority, routes, inScopeTotal := 0, 0, 0
	var unresolved []string
	for _, site := range inv.Sites {
		if !site.Authority {
			continue
		}
		authority++
		if requestTimeAuthorityScope(site) {
			inScopeTotal++
		}
		if len(site.Decisions) == 0 {
			unresolved = append(unresolved, fmt.Sprintf("%s:%d in %s %v: no decision route", site.Rel, site.Line, site.Func, site.Codes))
		}
		for _, route := range site.Decisions {
			routes++
			for _, in := range route.Inputs {
				if !in.Resolved {
					unresolved = append(unresolved, fmt.Sprintf("%s:%d in %s %v: route %s:%d input %s (%s)",
						site.Rel, site.Line, site.Func, site.Codes, route.Rel, route.Line, in.Expr, in.Producer))
				}
			}
		}
	}
	if authority == 0 {
		t.Fatal("inventory found no structured authority refusals")
	}
	if inScopeTotal == 0 {
		t.Fatal("request-time admission scope matched zero authority refusal sites")
	}

	witnesses := collectRequestTimeAuthorityWitnesses(t)
	unwitnessedInScope := rejectinventory.UnwitnessedDecisions(inv, requestTimeAuthorityScope, witnesses)
	unwitnessedAll := rejectinventory.UnwitnessedDecisions(inv, func(rejectinventory.Site) bool { return true }, witnesses)
	t.Logf("structured authority refusals: %d total sites (%d routes, %d unresolved); enforced request-time scope: %d/%d witnessed (%d unwitnessed); remaining non-request-time sites: %d",
		authority, routes, len(unresolved), inScopeTotal-len(unwitnessedInScope), inScopeTotal, len(unwitnessedInScope), len(unwitnessedAll)-len(unwitnessedInScope))
	for _, u := range unresolved {
		t.Errorf("unresolved authority decision: %s", u)
	}
	for _, f := range unwitnessedInScope {
		t.Errorf("unwitnessed request-time authority refusal: %s", f.String())
	}
}

// TestAuthorityRefusalSitesHaveExecutableWitnesses matches every scanned
// authority emission to a runtime witness by code and typed decision producer.
func TestAuthorityRefusalSitesHaveExecutableWitnesses(t *testing.T) {
	var witnesses []rejectinventory.Witness
	for _, collect := range []func(*testing.T) []rejectinventory.Witness{
		collectRequestTimeAuthorityWitnesses,
		collectExpandedCapabilityAuthorityWitnesses,
		collectBatch3AuthorityWitnesses,
		collectBatch4AuthorityWitnesses,
		collectBatch5AuthorityWitnesses,
		collectBatch6AuthorityWitnesses,
		collectBatch7AuthorityWitnesses,
		collectBatch8AuthorityWitnesses,
		collectBatch9AuthorityWitnesses,
	} {
		t.Run("collect", func(t *testing.T) { witnesses = append(witnesses, collect(t)...) })
	}
	for _, f := range rejectinventory.UnwitnessedDecisions(scanToolRejectEmission(t), func(rejectinventory.Site) bool { return true }, witnesses) {
		t.Errorf("unwitnessed authority refusal: %s", f)
	}
}

// Negative control: removing any required executable witness from the enforced
// request-time admission scope must fail rejectinventory.UnwitnessedDecisions
// and identify the affected site by file, code, and decision route.
func TestAuthorityRefusalWitnessGateDetectsUnwitnessedSite(t *testing.T) {
	t.Parallel()
	inv := scanToolRejectEmission(t)
	witnesses := collectRequestTimeAuthorityWitnesses(t)
	if got := rejectinventory.UnwitnessedDecisions(inv, requestTimeAuthorityScope, witnesses); len(got) != 0 {
		t.Fatalf("unmodified neighbour had unwitnessed sites: %v", got)
	}
	// Dropping the control-plane write_root witness must surface capability_path_authority.go:36.
	withoutWriteRoot := slices.DeleteFunc(slices.Clone(witnesses), func(w rejectinventory.Witness) bool {
		return w.State == "control_plane_write_root"
	})
	findings := rejectinventory.UnwitnessedDecisions(inv, requestTimeAuthorityScope, withoutWriteRoot)
	if len(findings) != 1 || findings[0].Site.Rel != "internal/tools/capability_path_authority.go" {
		t.Fatalf("expected 1 finding for capability_path_authority.go write_root, got %v", findings)
	}
	// Dropping the unsupported-form witness must surface program_effect_admission.go ValidateBound.
	withoutUnsupportedForm := slices.DeleteFunc(slices.Clone(witnesses), func(w rejectinventory.Witness) bool {
		return w.State == "validate_bound_unsupported_form"
	})
	formFindings := rejectinventory.UnwitnessedDecisions(inv, requestTimeAuthorityScope, withoutUnsupportedForm)
	if len(formFindings) != 1 || formFindings[0].Site.Rel != "internal/toolexecution/program_effect_admission.go" {
		t.Fatalf("expected 1 finding for program_effect_admission.go unsupported form, got %v", formFindings)
	}
}
