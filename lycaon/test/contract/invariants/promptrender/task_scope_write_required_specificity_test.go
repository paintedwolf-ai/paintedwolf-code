package promptrender

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// TestTaskScopeWriteRequiredNextStepsSpecificity holds that the refusal offers
// exactly the changes of workers that its reader can make.
func TestTaskScopeWriteRequiredNextStepsSpecificity(t *testing.T) {
	t.Parallel()
	s, err := LoadStock(t.Context())
	if err != nil {
		t.Fatalf("LoadStock: %v", err)
	}
	bundle, err := loadEffectiveOARNextStepsBundle(s)
	if err != nil {
		t.Fatalf("loadEffectiveOARNextStepsBundle: %v", err)
	}
	var rule *oar.Rule
	for _, r := range bundle.nextStepRules {
		if r.ID == "TASK_SCOPE_WRITE_REQUIRED" {
			rule = r
			break
		}
	}
	if rule == nil {
		t.Fatal("TASK_SCOPE_WRITE_REQUIRED rule not found in effective OAR bundle")
	}

	for name, tc := range map[string]struct {
		writes          []string
		rosterHasReader bool
		// want names, in order, the relation that each next step writes.
		want []string
	}{
		"starts and instructs workers with file reader":    {[]string{"workers.insert", "instructions.insert"}, true, []string{"INTO workers", "INTO workers", "INTO instructions"}},
		"starts and instructs workers without file reader": {[]string{"workers.insert", "instructions.insert"}, false, []string{"INTO workers", "INTO instructions"}},
		"starts workers with file reader":                  {[]string{"workers.insert"}, true, []string{"INTO workers", "INTO workers"}},
		"starts workers without file reader":               {[]string{"workers.insert"}, false, []string{"INTO workers"}},
		"instructs workers":                                {[]string{"instructions.insert"}, true, []string{"INTO instructions"}},
		"changes no worker with file reader":               {nil, true, nil},
		"changes no worker without file reader":            {nil, false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gc := oar.NewGuardContext()
			gc.Reach = promptstest.RecordsWriteReach(t, tc.writes, "command")
			gc.Workers.RosterHasFileReader = tc.rosterHasReader
			gc.ObservationData = map[string]any{"agent_type": "implementer", "scope_mode": "read", "tool": "command", "roster_has_file_reader": tc.rosterHasReader}
			got := oar.ResolveNextSteps(t.Context(), rule, gc)
			if got.Err != nil {
				t.Fatalf("resolve the next steps: %v", got.Err)
			}
			var wrote []string
			for _, call := range got.Calls {
				command, _ := call.Args["command"].(string)
				for _, relation := range []string{"INTO workers", "INTO instructions"} {
					if strings.Contains(command, relation) {
						wrote = append(wrote, relation)
					}
				}
			}
			if !slices.Equal(wrote, tc.want) || len(got.Calls) != len(tc.want) {
				t.Fatalf("next steps write %q, want %q: %q", wrote, tc.want, got.Text)
			}
			for _, relation := range []string{"INTO workers", "INTO instructions"} {
				if strings.Contains(got.Text, relation) != slices.Contains(tc.want, relation) {
					t.Errorf("the text and the calls differ about %s: %q", relation, got.Text)
				}
			}
			if !tc.rosterHasReader && strings.Contains(got.Text, "an agent that only reads") {
				t.Errorf("advised a read-only agent when roster has no file reader: %q", got.Text)
			}

			facts := oarcopy.FactsFromData(gc.ObservationData)
			facts[oar.NextStepsFact] = got.Text
			fix := strings.TrimSpace(oarcore.RenderCopy(rule.Copy.Fix, facts))
			if fix == "" || (got.Text != "" && fix != strings.TrimSpace(got.Text)) {
				t.Errorf("the refusal says %q, want its next steps %q", fix, got.Text)
			}
			if !tc.rosterHasReader && strings.Contains(fix, "read-only profile") {
				t.Errorf("fallback fix advised a read-only profile when roster has no file reader: %q", fix)
			}
		})
	}

	t.Run("failing_condition_reports_error", func(t *testing.T) {
		t.Parallel()
		badRule := *rule
		badRule.NextSteps = &oar.NextSteps{
			Steps: []oar.NextStep{{
				When: "invalid ===",
				Tool: "command",
				Say:  "Use {{ call }}.",
			}},
		}
		gc := oar.NewGuardContext()
		gc.Reach = toolreach.Offered([]string{"command"})
		got := oar.ResolveNextSteps(t.Context(), &badRule, gc)
		if got.Err == nil {
			t.Fatalf("expected error from invalid step condition, got nil (text=%q)", got.Text)
		}
	})
}
