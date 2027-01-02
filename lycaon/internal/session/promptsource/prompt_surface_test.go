package promptsource

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/loading"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/trainingcapture"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromptSurfaceNamesEachToolsSourceAndTheUnitsItAttached(t *testing.T) {
	ledger := turnload.NewLedger()
	ledger.Restore("session", turnload.Standing{
		Tools: []turnload.Load{{Tool: "fetch_url", Source: turnload.SourcePredicted}, {Tool: "web_search", Source: turnload.SourceCompanion, With: "fetch_url"}},
		Skill: &turnload.SkillPreload{Name: "review", Tool: "fetch_url"},
	}, nil)
	m := &Context{
		Prompts: prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}),
		Loading: &loading.Service{Ledger: ledger},
	}
	offered := []string{"command", "fetch_url", "web_search"}
	surface, err := m.PromptSurface(t.Context(), &api.Session{ID: "session"}, coordinatorRequestReader(t, offered, nil), offered)
	testutil.FailErr(t, "build prompt surface", err)
	want := []trainingcapture.OfferedTool{{Tool: "command", Source: "standing"}, {Tool: "fetch_url", Source: "predicted"}, {Tool: "web_search", Source: "companion", With: "fetch_url"}}
	if !slices.Equal(surface.Tools, want) {
		t.Fatalf("tools = %+v", surface.Tools)
	}
	if surface.Skill == nil || *surface.Skill != (trainingcapture.SkillRead{Name: "review", Tool: "fetch_url"}) {
		t.Fatalf("skill = %+v", surface.Skill)
	}
	if surface.TurnLoadReceiptID != 0 || len(surface.Units) == 0 {
		t.Fatalf("surface = %+v", surface)
	}
	attached := false
	for _, unit := range surface.Units {
		for _, tool := range unit.AttachedBy {
			if !slices.Contains(offered, tool) {
				t.Fatalf("unit %q attached by a tool that was not offered: %q", unit.ID, tool)
			}
			attached = true
		}
	}
	if !attached {
		t.Fatal("no unit names the offered tool that attached it")
	}
}

// coordinatorRequestReader is a coordinator request offering names.
func coordinatorRequestReader(t *testing.T, offered []string, schemas map[string]map[string]any) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, WebSearch: true, SessionMode: "agent"}, prompts.TurnProjection{
		ProfileID:        prompts.CoordinatorProfileID,
		Plan:             toolsurface.Compile(offered, nil),
		Offered:          offered,
		ProjectedSchemas: schemas,
	})
	testutil.FailErr(t, "request reader", err)
	return reader
}
