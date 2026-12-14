package oar

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcore"
)

func TestProjectedSourceNavPolicySuppressesEmptySummaryAndRendersAllRoutes(t *testing.T) {
	setupAuthorCheckRenderer(t)
	moduleRoot := configlayout.FindModuleRoot()
	repoRoot := filepath.Dir(moduleRoot)
	schemasDir := filepath.Join(repoRoot, "schemas")
	if err := InstallEngineDeclarationBundled(schemasDir); err != nil {
		t.Fatalf("install engine declaration: %v", err)
	}
	loader, err := NewLoader(schemasDir)
	if err != nil {
		t.Fatalf("oar loader: %v", err)
	}
	rs, err := loader.LoadEffectivePolicy()
	if err != nil {
		t.Fatalf("load stock OAR policy: %v", err)
	}
	hints, err := guidance.LoadHintConfigStock()
	if err != nil {
		t.Fatalf("load hint config: %v", err)
	}
	pipeline := NewGuardPipeline(rs, loader, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolPost)
	renderer := NewRenderer(guidance.NewStaticRejectFormatter(hints), nil)

	routes := []struct {
		policy  string
		summary string
	}{
		{
			policy:  "SOURCE_AREA_CONTEXT",
			summary: "Area pkg: 2 files, 0 subdirs; guides: README.md.",
		},
		{
			policy:  "SOURCE_READ_CONTEXT",
			summary: "Read pkg/a.go:10-20 is inside func Handle (lines 5-40).",
		},
		{
			policy:  "SOURCE_WRITE_CALLS",
			summary: "Calls named Compute: 2 sites in 1 file (complete) e.g. pkg/use.go:14.",
		},
	}

	for _, tc := range routes {
		assertSourceNavSuppressed(t, pipeline, tc.policy, "empty_summary", newSourceNavContext(tc.policy, "", nil, nil))
		assertSourceNavSuppressed(t, pipeline, tc.policy, "whitespace_summary", newSourceNavContext(tc.policy, "   \t\n", nil, nil))
		assertSourceNavSuppressed(t, pipeline, tc.policy, "observation_blank_summary_override",
			newSourceNavContext(tc.policy, tc.summary, map[string]any{"source_nav_summary": "   "}, nil))
		assertSourceNavSuppressed(t, pipeline, tc.policy, "published_blank_summary_override",
			newSourceNavContext(tc.policy, tc.summary, nil, map[string]any{"paintedwolf.source_nav_summary": ""}))
		assertSourceNavSuppressed(t, pipeline, tc.policy, "observation_policy_override_without_summary",
			newSourceNavContext("", "", map[string]any{"source_nav_policy": tc.policy}, nil))
		assertSourceNavSuppressed(t, pipeline, tc.policy, "published_policy_override_without_summary",
			newSourceNavContext("", "", nil, map[string]any{"paintedwolf.source_nav_policy": tc.policy}))

		gc := newSourceNavContext(tc.policy, tc.summary, nil, nil)
		got := activation(gc)
		if got["paintedwolf.source_nav_policy"] != tc.policy {
			t.Fatalf("%s projected policy %q, want %q", tc.policy, got["paintedwolf.source_nav_policy"], tc.policy)
		}
		res, evalErr := pipeline.EvaluateBlock(t.Context(), AnchorToolPost, gc)
		if evalErr != nil {
			t.Fatalf("%s EvaluateBlock: %v", tc.policy, evalErr)
		}
		if res == nil || res.Decision == nil || res.Decision.Code != tc.policy || res.Decision.Effect != oarcore.EffectWarn {
			t.Fatalf("%s normal route unexpected result: %+v", tc.policy, res)
		}
		rendered, renderErr := renderer.Render(t.Context(), StageFromAnchor(AnchorToolPost), res.Decision)
		if renderErr != nil {
			t.Fatalf("%s Render: %v", tc.policy, renderErr)
		}
		if len(rendered) != 1 || !strings.Contains(rendered[0].Text, tc.summary) {
			t.Fatalf("%s rendered decision missing summary %q: %+v", tc.policy, tc.summary, rendered)
		}
	}
}

func newSourceNavContext(policy, summary string, obsData, published map[string]any) *GuardContext {
	gc := NewGuardContext()
	gc.Invocation.Tool = "command"
	gc.Source.SourceNavPolicy = policy
	gc.Source.SourceNavSummary = summary
	gc.ObservationData = obsData
	gc.Published = published
	return gc
}

func assertSourceNavSuppressed(t *testing.T, pipeline *GuardPipeline, policy, label string, gc *GuardContext) {
	t.Helper()
	got := activation(gc)
	if got["paintedwolf.source_nav_policy"] != "" {
		t.Fatalf("%s (%s) projected policy %q, want empty", policy, label, got["paintedwolf.source_nav_policy"])
	}
	res, err := pipeline.EvaluateBlock(t.Context(), AnchorToolPost, gc)
	if err != nil {
		t.Fatalf("%s (%s) EvaluateBlock: %v", policy, label, err)
	}
	if res != nil && res.Decision != nil {
		t.Fatalf("%s (%s) fired unexpectedly: decision=%+v", policy, label, res.Decision)
	}
}
