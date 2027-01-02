package promptrender

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// The full sweep owns every state. This test refuses each effect to one
// recipient for each combination of the effects its command holds, posture,
// surface, and mode.
func TestCommandEffectRefusalsNameTheEffect(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "load worker states", err)
	all, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "build authority cells", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build harness", err)
	seen := map[string]bool{}
	var cells []oarproducers.AuthCell
	for _, cell := range all {
		key := fmt.Sprint(cell.Role, cell.Mode, cell.Posture, cell.SurfaceID, cell.ProfileID, cell.Reach.Status("command"))
		for _, mark := range []string{toolcontract.ReachCommandMutation, toolcontract.ReachCommandExternalExec, toolcontract.ReachCommandNetworkEgress} {
			key += fmt.Sprint("/", cell.Auth.Reader.Held()[mark])
		}
		if !seen[key] {
			seen[key] = true
			cells = append(cells, cell)
		}
	}
	var summary CartesianSummary
	contractcheck.FailErr(t, "refuse command effects", runCommandEffectRefusals(ctx, stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

// Invariant (a): no shipped policy template tests a closed-vocabulary fact
// (such as paintedwolf.session_mode or paintedwolf.refusal_cause) for bare presence.
func TestPolicyTemplatesNeverTestClosedListFactsForPresence(t *testing.T) {
	policyDir := filepath.Join("..", "..", "..", "..", "config", "packs", "painted-wolf", "platform", "policy")
	entries, err := os.ReadDir(policyDir)
	contractcheck.FailErr(t, "read policy dir", err)
	closedFacts := []string{"paintedwolf.session_mode", "paintedwolf.refusal_cause"}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(policyDir, entry.Name()))
		contractcheck.FailErr(t, "read policy "+entry.Name(), rErr)
		src := string(raw)
		for _, fact := range closedFacts {
			re := regexp.MustCompile(`\{%\s*if\s+(?:not\s+)?` + regexp.QuoteMeta(fact) + `\s*%\}`)
			if loc := re.FindString(src); loc != "" {
				t.Errorf("%s tests closed-list fact %s for bare presence: %s", entry.Name(), fact, loc)
			}
		}
	}
}

// Decision 047 point 3: when a query hits a folder table on the wrong database,
// the refusal dynamically names this session's visible folder databases as the
// prompt spells them (e.g. "$db/<folder>.db").
func TestFolderTableDatabaseRefusalNamesSessionDatabases(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "load worker states", err)
	all, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "build authority cells", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build harness", err)

	var cell oarproducers.AuthCell
	found := false
	for _, c := range all {
		if c.Role == "worker" && c.Reach.AcceptsField("command", "command") && c.Reach.ProgramMode("sqlite3", "query") {
			cell = c
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no worker cell with sqlite3 query reach found")
	}
	reject := &toolrejection.ToolReject{
		Code: policycode.CommandDatabaseStopped,
		Data: map[string]any{
			"command":                  "sqlite3",
			"database_reason":          "unknown_object",
			"database_missing_table":   "`source_files`",
			"database_table_in_folder": true,
		},
		DatabaseRecovery: func(context.Context, string, string) (toolrejection.DatabaseRecovery, bool) {
			return toolrejection.DatabaseRecovery{
				Visible: []string{`"$db/coropa.db"`, `"$db/shared.db"`},
			}, true
		},
	}
	obs := h.ObserveRejectedTool(ctx, cell, "command", nil, reject)
	if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Body == "" {
		t.Fatalf("refusal lost text: %+v", obs)
	}
	for _, want := range []string{`"$db/coropa.db"`, `"$db/shared.db"`} {
		if !strings.Contains(obs.Body, want) {
			t.Fatalf("folder-table refusal did not name session folder database %s:\n%s", want, obs.Body)
		}
	}
}

func TestStepRefusalUsesTrueWorkflowPhaseAndLaterSteps(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "load worker states", err)
	all, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "build authority cells", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build harness", err)
	ops, err := loadSampleCommandOps()
	contractcheck.FailErr(t, "load sample ops", err)
	baseProfiles, err := sandbox.LoadToolProfilesWithCatalog(stock.Catalog)
	contractcheck.FailErr(t, "load base profiles", err)
	defs := make([]toolcontract.OperationDefinition, 0, len(ops))
	for _, op := range ops {
		defs = append(defs, op.def)
	}
	var mutationOp sampleCommandOp
	for _, op := range ops {
		if op.class == toolcontract.CommandMutation {
			mutationOp = op
			break
		}
	}
	findCell := func(surfaceID string, mode api.SessionMode) oarproducers.AuthCell {
		t.Helper()
		for _, c := range all {
			if c.Role == "coordinator" && c.Mode == mode && c.Posture == api.SessionPostureOrchestrate && c.SurfaceID == surfaceID {
				return c
			}
		}
		t.Fatalf("no coordinator cell for surface=%s mode=%s posture=orchestrate", surfaceID, mode)
		return oarproducers.AuthCell{}
	}

	cases := []struct {
		name           string
		surfaceID      string
		wantPhase      string
		wantLaterClaim bool
	}{
		{
			name:           "recon-pack middle step execute (implement_routing) has no later mutation step",
			surfaceID:      "implement_routing",
			wantPhase:      "execute",
			wantLaterClaim: false,
		},
		{
			name:           "recon-pack last step report (implement_synthesis) names phase not surface",
			surfaceID:      "implement_synthesis",
			wantPhase:      "report",
			wantLaterClaim: false,
		},
		{
			name:           "chat without workflow on implement_routing omits step name and later claim",
			surfaceID:      "implement_routing",
			wantPhase:      "",
			wantLaterClaim: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cell := findCell(tc.surfaceID, api.SessionModeAgent)
			exec, err := realExecutorForCell(baseProfiles, cell)
			contractcheck.FailErr(t, "build executor", err)
			surf, err := exec.Metadata.FreezeProgramSurface(ctx, platform.ToolFilter{
				ProfileID: cell.ProfileID,
				SurfaceID: cell.SurfaceID,
			}, defs)
			contractcheck.FailErr(t, "freeze surface", err)
			reject := toolrejection.AsToolReject(surf.ValidateOperation(mutationOp.bound))
			if reject == nil || reject.Code != policycode.CommandEffectNotAllowed {
				t.Fatalf("want COMMAND_EFFECT_NOT_ALLOWED, got %+v", reject)
			}
			obs := h.ObserveRejectedTool(ctx, cell, "command", nil, reject)
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Body == "" {
				t.Fatalf("refusal lost text: %+v", obs)
			}
			if strings.Contains(obs.Body, tc.surfaceID) {
				t.Errorf("refusal leaked surface ID %q instead of phase name:\n%s", tc.surfaceID, obs.Body)
			}
			if tc.wantPhase != "" && !strings.Contains(obs.Body, fmt.Sprintf("step **%s**", tc.wantPhase)) {
				t.Errorf("refusal missing phase name %q:\n%s", tc.wantPhase, obs.Body)
			}
			hasLater := strings.Contains(obs.Body, "a later step of this workflow")
			if hasLater != tc.wantLaterClaim {
				t.Errorf("refusal later-step claim = %v, want %v:\n%s", hasLater, tc.wantLaterClaim, obs.Body)
			}
		})
	}
}
