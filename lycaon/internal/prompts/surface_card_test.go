package prompts_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSurfaceCardTracksRoster(t *testing.T) {
	card := prompts.SurfaceCard{Label: "investigate", Rule: "rule", PublishesText: true}
	for _, tc := range []struct {
		offered  []string
		mutates  bool
		product  bool
		edit     bool
		run      bool
		dispatch bool
	}{
		{[]string{"recall"}, true, true, false, false, false},
		{[]string{"command"}, false, true, false, false, false},
		{[]string{"command"}, true, true, true, true, false},
		{[]string{"command"}, true, false, false, true, false},
		{[]string{"restore_version"}, false, true, true, false, false},
		{[]string{"restore_version"}, false, false, false, false, false},
		{[]string{"task"}, false, false, false, false, true},
		{[]string{"restore_version", "task"}, true, true, true, false, true},
		{[]string{"command", "task"}, true, true, true, true, true},
		{[]string{"command", "task"}, true, false, false, true, true},
	} {
		got := prompts.CoordinatorSurfaceCardVars(card, tc.offered, tc.mutates, tc.product)
		if got.MayEdit != tc.edit || got.MayRun != tc.run || got.MayDispatch != tc.dispatch ||
			got.Label != card.Label || got.Rule != card.Rule || !got.PublishesText || len(got.OnlyTools) != 0 {
			t.Errorf("roster %+v produced %+v", tc, got)
		}
	}
}

func TestSurfaceCardParkAndWrapup(t *testing.T) {
	tools := []string{"wait", "worker_cancel", "answer_decision", "update_progress", "ask_user"}
	offered := append([]string{"recall"}, tools...)
	park := prompts.CoordinatorSurfaceCardVars(prompts.SurfaceCard{Label: "waiting on workers"}, offered, false, false)
	if !slices.Equal(park.OnlyTools, tools) || park.MayEdit || park.MayRun || park.MayDispatch {
		t.Fatalf("waiting capabilities = %+v", park)
	}
	wrap := prompts.CoordinatorSurfaceCardVars(prompts.SurfaceCard{Label: "wrapup", Rule: "rule"}, offered, false, false)
	if len(wrap.OnlyTools) != 0 || wrap.MayEdit || wrap.MayRun || wrap.MayDispatch {
		t.Fatalf("wrapup capabilities = %+v", wrap)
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
