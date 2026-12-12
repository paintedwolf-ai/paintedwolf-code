package assembly

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type fixedBoardBuilder struct{ snap api.BoardSnapshot }

func (b fixedBoardBuilder) BuildBoardSnapshot(context.Context, string, string, string, api.BoardDetailLevel, []projectroot.RootRef) (*api.BoardSnapshot, error) {
	snap := b.snap
	return &snap, nil
}

// A session's route never changes the board its coordinator reads.
func TestEveryProviderKindRendersTheSameBoard(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surface catalog", err)
	kinds := shippedProviderKinds(t)
	boards := []api.BoardSnapshot{
		{PackContentHash: "idle"},
		{PackContentHash: "scanned", Scans: &api.BoardScansSlice{CurrentAssessment: &api.BoardScanSummary{AssessmentID: "assessment-1", Status: api.CodeScanStatusComplete}}},
	}
	workspace := t.TempDir()
	render := func(reader prompts.Reader, board api.BoardSnapshot, legend bool, sess *api.Session) string {
		engine := NewBoardEngine(fixedBoardBuilder{snap: board}, nil, nil)
		engine.SetInjectRenderer(renderer)
		engine.SetIncludeScanLegend(func() bool { return legend })
		engine.now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC) }
		block, ok := engine.PrependBoardIfChanged(t.Context(), sess, reader, api.CoordinatorRunContext{})
		if !ok {
			t.Fatalf("board for %+v did not render", sess)
		}
		return block
	}
	for _, surfaceID := range catalog.SurfaceIDs() {
		reader := coordinatorSurfaceReader(t, surfaceID)
		for _, board := range boards {
			for _, legend := range []bool{true, false} {
				base := api.Session{ID: "s1", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: workspace, AgentType: "coordinator"}
				unrouted := render(reader, board, legend, &base)
				for _, kind := range kinds {
					routed := base
					routed.ProviderID, routed.Model = kind, kind+"-model"
					if got := render(reader, board, legend, &routed); got != unrouted {
						t.Errorf("surface %s, board %s, legend %v, provider kind %s:\n%s\nunrouted:\n%s", surfaceID, board.PackContentHash, legend, kind, got, unrouted)
					}
				}
			}
		}
	}
}

func coordinatorSurfaceReader(t *testing.T, surfaceID string) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surfaceID}, 1)
	testutil.FailErr(t, "compile "+surfaceID, err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		SessionMode: string(api.SessionModeAgent),
		Profiles:    profiles,
		RootCount:   1,
		WebSearch:   true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   plan.ImmediateNames(),
	})
	testutil.FailErr(t, "NewReader "+surfaceID, err)
	return reader
}

// shippedProviderKinds lists the provider kinds the shipped catalog offers.
func shippedProviderKinds(t *testing.T) []string {
	t.Helper()
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml"))
	testutil.FailErr(t, "load provider catalog", err)
	var kinds []string
	for _, template := range catalog.KindTemplates() {
		kinds = append(kinds, template.Kind)
	}
	if len(kinds) == 0 {
		t.Fatal("shipped provider catalog offers no kinds")
	}
	return kinds
}
