package prompts_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSurfaceCardTracksRoster(t *testing.T) {
	card := prompts.SurfaceCard{Label: "investigate", Rule: "rule", PublishesText: true}
	for _, tc := range []struct {
		offered  []string
		reach    prompts.SurfaceReach
		writes   prompts.StepWrites
		dispatch bool
	}{
		{[]string{"recall"}, prompts.SurfaceReach{EveryPath: true}, prompts.StepWritesNone, false},
		{[]string{"command"}, prompts.SurfaceReach{ChangesFiles: true, EveryPath: true}, prompts.StepWritesProject, false},
		{[]string{"restore_version"}, prompts.SurfaceReach{ChangesFiles: true}, prompts.StepWritesNamed, false},
		{[]string{"task"}, prompts.SurfaceReach{}, prompts.StepWritesNone, true},
		{[]string{"restore_version", "task"}, prompts.SurfaceReach{ChangesFiles: true, EveryPath: true}, prompts.StepWritesProject, true},
	} {
		want := prompts.SurfaceCardVars{Label: card.Label, Rule: card.Rule, PublishesText: true, Writes: tc.writes, MayDispatch: tc.dispatch}
		if got := prompts.CoordinatorSurfaceCardVars(card, tc.offered, tc.reach); got != want {
			t.Errorf("roster %+v produced %+v, want %+v", tc, got, want)
		}
	}
}

func TestSurfaceCardWithoutLabelRendersNothing(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	for _, family := range []string{"", "investigate", "orchestrate", "wrapup"} {
		vars := map[string]any{"surface_card_label": "", "execution_mode": family, "card_may_dispatch": true}
		out, err := engine.Render(t.Context(), "partials/coordinator-surface-card.md", vars)
		testutil.FailErr(t, "render unlabeled card", err)
		if strings.TrimSpace(out) != "" {
			t.Fatalf("family %q without a label rendered %q", family, out)
		}
	}
}
