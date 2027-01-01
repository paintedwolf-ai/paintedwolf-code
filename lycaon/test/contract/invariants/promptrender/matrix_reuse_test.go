package promptrender

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolrejection"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// The matrix evaluates a refusal once for each recipient. That is sound only
// if every cell of the recipient would have received the same refusal.
func TestRefusalIsEvaluatedOncePerRecipient(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "load worker states", err)
	cells, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "build authority cells", err)
	reusing, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build reusing harness", err)
	each, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build control harness", err)

	facts := databaseRecoveryFacts(toolrejection.DatabaseVisibleCap+3, true, true, true)
	rejection := &toolrejection.ToolReject{
		Code: policycode.CommandDatabaseNameUnknown, NoFallback: true,
		Data:             map[string]any{"path": "@db/hidden-label.db"},
		DatabaseRecovery: func(context.Context, string, string) (toolrejection.DatabaseRecovery, bool) { return facts, true },
	}
	recipients := map[oarproducers.RefusalRecipient]bool{}
	for _, cell := range cells {
		recipients[cell.RefusalRecipient()] = true
	}
	err = runCellSweeps(ctx, cells, &CartesianSummary{}, func(ctx context.Context, _ int, cell oarproducers.AuthCell, _ *CartesianSummary) error {
		got := reusing.ObserveRejectedToolOnce(ctx, cell, cell.RefusalRecipient(), "unknown database", "command", nil, rejection)
		want := each.ObserveRejectedTool(ctx, cell, "command", nil, rejection)
		if !reflect.DeepEqual(got, want) {
			return fmt.Errorf("%s received another recipient's refusal:\n%+v\nwant\n%+v", cell.Label, got, want)
		}
		return nil
	})
	contractcheck.FailErr(t, "deliver the refusal to every cell", err)
	if len(recipients) == len(cells) {
		t.Fatalf("no two of %d cells share a recipient", len(cells))
	}
	if reusing.EvalCount != len(recipients) {
		t.Fatalf("%d evaluations for %d recipients of %d cells", reusing.EvalCount, len(recipients), len(cells))
	}
}

// A standing prompt assembled from templates rendered for other recipients
// must equal the prompt rendered for its own recipient alone.
func TestStandingTemplateIsRenderedOncePerInput(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	states, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	engine := stock.Engine()
	units, err := prompts.UnitCatalogForEngine(engine)
	contractcheck.FailErr(t, "load prompt units", err)
	skillList, err := StockSkills(stock)
	contractcheck.FailErr(t, "load stock skills", err)
	cache := hoststate.NewRenderCache()
	reusing := reusingRenderer{engine: engine, inputs: stockRenderInputs(stock), cache: cache, revision: stock.Catalog.Revision}

	type prompt struct {
		id     string
		render func(prompts.UnitRenderer) (string, error)
	}
	var samples []prompt
	seen := map[string]bool{}
	for i, st := range states {
		kind := fmt.Sprint(st.TurnProfile.SurfaceID, st.SessionMode, st.Loading, st.HasGit)
		if st.Excluded || st.PackOverlayID != "stock" || seen[kind] {
			continue
		}
		seen[kind] = true
		auth, err := hoststate.FreezeTurnAuthority(ctx, st)
		contractcheck.FailErr(t, "freeze coordinator authority", err)
		vars, err := buildCoordinatorStandingVars(st, auth.Reader, skillList, prompts.ExecutionModePromptTransition{}, i%2 == 0)
		contractcheck.FailErr(t, "build standing variables", err)
		samples = append(samples, prompt{id: st.ID, render: func(r prompts.UnitRenderer) (string, error) {
			return renderStandingFromVars(ctx, r, units, st.TurnProfile, auth.Reader.Selection(), vars)
		}})
	}
	for _, p := range samples {
		want, err := p.render(engine)
		contractcheck.FailErr(t, "render "+p.id, err)
		got, err := p.render(reusing)
		contractcheck.FailErr(t, "render "+p.id+" from shared templates", err)
		if got != want {
			t.Fatalf("%s received another recipient's template:\n%s\nwant\n%s", p.id, got, want)
		}
	}
	reused, rendered, _ := cache.Stats()
	if reused == 0 {
		t.Fatalf("%d prompts shared none of %d templates", len(samples), rendered)
	}
	for _, p := range samples {
		_, err := p.render(reusing)
		contractcheck.FailErr(t, "render "+p.id+" again", err)
	}
	if _, again, _ := cache.Stats(); again != rendered {
		t.Fatalf("known inputs were rendered %d more times", again-rendered)
	}
}
