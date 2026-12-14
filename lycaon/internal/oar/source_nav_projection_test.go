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
		for _, blank := range []struct {
			name    string
			summary string
		}{
			{name: "empty", summary: ""},
			{name: "whitespace", summary: "   \t\n"},
		} {
			gc := &GuardContext{
				Anchor: AnchorToolPost,
				Tool:   "command",
				Source: SourceFacts{
					SourceNavPolicy:  tc.policy,
					SourceNavSummary: blank.summary,
				},
			}
			got := activation(gc)
			if got["paintedwolf.source_nav_policy"] != "" {
				t.Fatalf("%s (%s summary) projected policy %q, want empty", tc.policy, blank.name, got["paintedwolf.source_nav_policy"])
			}
			res := pipeline.Evaluate(t.Context(), gc)
			if res.Blocked || len(res.Advisories) != 0 {
				t.Fatalf("%s (%s summary) fired unexpectedly: blocked=%v advisories=%+v", tc.policy, blank.name, res.Blocked, res.Advisories)
			}
		}

		gc := &GuardContext{
			Anchor: AnchorToolPost,
			Tool:   "command",
			Source: SourceFacts{
				SourceNavPolicy:  tc.policy,
				SourceNavSummary: tc.summary,
			},
		}
		got := activation(gc)
		if got["paintedwolf.source_nav_policy"] != tc.policy {
			t.Fatalf("%s projected policy %q, want %q", tc.policy, got["paintedwolf.source_nav_policy"], tc.policy)
		}
		res := pipeline.Evaluate(t.Context(), gc)
		if res.Blocked || len(res.Advisories) != 1 || res.Advisories[0].Code != tc.policy || res.Advisories[0].Effect != oarcore.EffectWarn {
			t.Fatalf("%s normal route unexpected evaluation: blocked=%v advisories=%+v", tc.policy, res.Blocked, res.Advisories)
		}
		rendered := renderer.RenderAdvisory(res.Advisories[0], gc)
		if !strings.Contains(rendered, tc.summary) {
			t.Fatalf("%s rendered advisory missing summary %q: %q", tc.policy, tc.summary, rendered)
		}

		// Overlay edge cases: ObservationData and Published must not bypass the
		// coupled nonblank-summary invariant.
		overlayCases := []struct {
			name string
			gc   *GuardContext
		}{
			{
				name: "observation_blank_summary_override",
				gc: &GuardContext{
					Anchor: AnchorToolPost,
					Tool:   "command",
					Source: SourceFacts{
						SourceNavPolicy:  tc.policy,
						SourceNavSummary: tc.summary,
					},
					ObservationData: map[string]any{"source_nav_summary": "   "},
				},
			},
			{
				name: "published_blank_summary_override",
				gc: &GuardContext{
					Anchor: AnchorToolPost,
					Tool:   "command",
					Source: SourceFacts{
						SourceNavPolicy:  tc.policy,
						SourceNavSummary: tc.summary,
					},
					Published: map[string]any{"paintedwolf.source_nav_summary": ""},
				},
			},
			{
				name: "observation_policy_override_without_summary",
				gc: &GuardContext{
					Anchor:          AnchorToolPost,
					Tool:            "command",
					ObservationData: map[string]any{"source_nav_policy": tc.policy},
				},
			},
			{
				name: "published_policy_override_without_summary",
				gc: &GuardContext{
					Anchor:    AnchorToolPost,
					Tool:      "command",
					Published: map[string]any{"paintedwolf.source_nav_policy": tc.policy},
				},
			},
		}
		for _, oc := range overlayCases {
			ovGot := activation(oc.gc)
			if ovGot["paintedwolf.source_nav_policy"] != "" {
				t.Fatalf("%s (%s) projected policy %q, want empty", tc.policy, oc.name, ovGot["paintedwolf.source_nav_policy"])
			}
			ovRes := pipeline.Evaluate(t.Context(), oc.gc)
			if ovRes.Blocked || len(ovRes.Advisories) != 0 {
				t.Fatalf("%s (%s) fired unexpectedly: blocked=%v advisories=%+v", tc.policy, oc.name, ovRes.Blocked, ovRes.Advisories)
			}
		}
	}
}
