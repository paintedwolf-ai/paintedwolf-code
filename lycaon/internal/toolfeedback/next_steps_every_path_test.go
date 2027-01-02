package toolfeedback

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// A refusal whose card shows next steps shows the ones its call can reach,
// whether a rule decided it, none did, or it is said as a nudge.
func TestEveryRefusalShowsItsReachableNextSteps(t *testing.T) {
	bp := stockBlockPlane(t)
	rules, formatter := bp.Pipeline.Rules(), bp.Renderer.Reject.(*guidance.StaticRejectFormatter)
	formatter.SetNextSteps(tools.HintNextStepsResolver(rules))
	programs := toolreach.TableFromPrograms(func(string) bool { return true }).
		WithRecordsDatabase(recordrelations.QuotedOperand(recordrelations.DefaultNamespace, recordrelations.RecordsName)).
		WithRecordRelations(func(string, string) bool { return true }).
		WithRecordWrites(map[string]bool{"plan.insert": true, "plan.update": true, "result_acknowledgements.insert": true}).
		WithDatabaseCommands(func(context.Context, []string) bool { return true })
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "request_tools"}).WithProgramTable(programs))

	cfg, err := guidance.LoadHintConfigStock()
	if err != nil {
		t.Fatal(err)
	}
	shown := map[string]string{}
	for _, code := range slices.Sorted(maps.Keys(cfg.HintCodes)) {
		rule, ok := rules.Get(code)
		if !ok || rule.NextSteps == nil {
			continue
		}
		entry := cfg.HintCodes[code]
		data := map[string]any{}
		if len(entry.Scenarios) > 0 {
			data = guidance.ScenarioVars(entry, entry.Scenarios[0])
		}
		const mark = "STEPS SHOWN HERE"
		marked, err := guidance.RenderUnifiedRejectBlock(ctx, code, entry, data, func(context.Context, string, map[string]any) string { return mark })
		if err != nil || !strings.Contains(marked, mark) {
			continue
		}
		want := tools.HintNextSteps(ctx, rules, code, data)
		if want == "" {
			continue
		}
		shown[code] = want
		refused := &toolrejection.ToolReject{Code: policycodetest.Resolve(t, code), Data: data}
		paths := map[string]func() string{
			"card":  func() string { return toolrejection.RenderReject(ctx, refused, formatter).Error() },
			"nudge": func() string { return said(guidance.FormatCoordinatorNudge(ctx, formatter, code, data)) },
		}
		if rule.Anchor != oar.AnchorToolRejected {
			paths["observed rejection"] = func() string {
				tool, _ := data["tool"].(string)
				if err := bp.RejectObservation(ctx, tool, "coordinator", nil, refused); err != nil {
					return err.Error()
				}
				return toolrejection.RenderReject(ctx, refused, formatter).Error()
			}
		}
		for path, render := range paths {
			if text := render(); !strings.Contains(text, want) {
				t.Errorf("%s as %s lacks %q:\n%s", code, path, want, text)
			}
		}
	}
	for code, statement := range map[string]string{
		"PROGRESS_MISSING":                 "INSERT INTO plan",
		"PROGRESS_RECONCILIATION_REQUIRED": "INSERT INTO result_acknowledgements",
	} {
		if !strings.Contains(shown[code], statement) {
			t.Errorf("%s leads to %q, want %s", code, shown[code], statement)
		}
	}
}

func said(text string, err error) string {
	if err != nil {
		return err.Error()
	}
	return text
}
