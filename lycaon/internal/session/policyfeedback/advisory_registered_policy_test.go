package policyfeedback_test

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// stockPostInvokeWarnRules returns every tool.post_invoke warn rule of the
// effective stock policy set.
func stockPostInvokeWarnRules(t *testing.T) []*oar.Rule {
	t.Helper()
	repoRoot := filepath.Dir(configlayout.FindModuleRoot())
	testutil.FailErr(t, "install anchor catalog", anchorcatalog.InstallBundled())
	testutil.FailErr(t, "install OAR engine declaration", oar.InstallEngineDeclarationBundled(filepath.Join(repoRoot, "schemas")))
	catalog, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "load bundled catalog", err)
	loader, err := oar.NewLoader(filepath.Join(repoRoot, "schemas"))
	testutil.FailErr(t, "new OAR loader", err)
	loader.SetDetectors(oar.HostDetectors(nil))
	rs, err := loader.LoadEffectivePolicyWithCatalog(catalog)
	testutil.FailErr(t, "load effective policy", err)
	var out []*oar.Rule
	for _, r := range rs.OnAnchor(oar.AnchorToolPost) {
		if r.Effect == oarcore.EffectWarn {
			out = append(out, r)
		}
	}
	return out
}

// For every registered tool.post_invoke warn policy, every combination of
// optional copy fields, fitting and overflowing copy, and readers with and
// without a reachable detail location: mandatory warnings and fitting optional
// warnings are delivered exactly as rendered; overflowing optional warnings are
// bounded to their ceiling with whole framing, and name the retained detail
// whenever the reader can open it.
func TestPostInvokeWarnDeliveryOverEveryRegisteredPolicy(t *testing.T) {
	f := newAdvisoryFixture(t, outputviews.DefaultMaxSessionOutputBytes)
	rules := stockPostInvokeWarnRules(t)
	optionalFields := []string{"instead", "why", "fix", "cause"}
	const stdout = "stdout-ok"
	classes := map[bool]int{}
	for _, r := range rules {
		optional := guidance.IsOptionalPostInvokeWarn(r.Anchor, string(r.Effect), r.Category, r.Emit)
		ceiling := guidance.OptionalPostInvokeCeiling(r.Emit)
		for mask := range 1 << len(optionalFields) {
			for _, reps := range []int{1, 60} {
				copyMap := map[string]string{
					"message": "Policy notice",
					"what":    "Observed " + strings.Repeat("詳細/path/segment ", reps) + "end.",
				}
				for i, field := range optionalFields {
					if mask&(1<<i) != 0 {
						copyMap[field] = field + ": " + strings.Repeat("detail text ", reps) + "end."
					}
				}
				for _, withReader := range []bool{false, true} {
					label := fmt.Sprintf("%s-%x-%d-%t", r.ID, mask, reps, withReader)
					res := &oar.PipelineResult{Enforced: true, Decision: &oar.Decision{Effect: oarcore.EffectWarn, Code: r.ID, Category: r.Category, Emit: r.Emit, Copy: copyMap}}
					baseCtx := reachCtx(t.Context(), []string{"wait"}, false, nil)
					if withReader {
						baseCtx = reachCtx(t.Context(), []string{"command", "recall"}, true, fullRecallSchema)
					}
					ctx := guidance.WithAdvisoryDeliveryMeta(baseCtx, guidance.AdvisoryDeliveryMeta{
						SessionID: f.sessionID, ProjectID: f.projectID, ToolName: "command",
						ToolCallID: "call-" + label, OccurrenceKey: "occ-" + label, SessionOutputDir: f.outputDir,
						Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
					})
					baseline, _, err := f.svc.RenderResult(ctx, oar.AnchorToolPost, res)
					got, facts := f.svc.DeliverPostToolResult(ctx, oar.AnchorToolPost, stdout, res)
					if err != nil || baseline == nil || strings.TrimSpace(baseline.Body) == "" {
						if got != stdout {
							t.Fatalf("%s: unrenderable warning changed the output: %q", label, got)
						}
						continue
					}
					classes[optional]++
					rendered := stdout + "\n" + baseline.Body
					if !optional || len(rendered)-len(stdout) <= ceiling {
						if got != rendered {
							t.Fatalf("%s: delivered\n%q\nwant as rendered\n%q", label, got, rendered)
						}
						continue
					}
					delta := strings.TrimPrefix(got, stdout)
					if len(delta) > ceiling || !utf8.ValidString(delta) || !strings.HasSuffix(delta, "\nCode: "+r.ID) {
						t.Fatalf("%s: bounded delivery %d bytes over ceiling %d or framing lost:\n%s", label, len(delta), ceiling, delta)
					}
					path, _ := facts.FeedbackFor(r.ID).Details["advisory_output_path"].(string)
					if withReader && path != "" && !strings.Contains(delta, path) {
						t.Fatalf("%s: reachable detail %q not named:\n%s", label, path, delta)
					}
					if !withReader && strings.Contains(delta, "@output/") {
						t.Fatalf("%s: unreachable detail named:\n%s", label, delta)
					}
				}
			}
		}
	}
	if classes[true] == 0 || classes[false] == 0 {
		t.Fatalf("policy set exercised optional=%d mandatory=%d warnings; both classes are required", classes[true], classes[false])
	}
}

// For every list-bearing optional warning, list size around the producer cap,
// name length and rune width, and completeness: a bounded delivery never shows
// part of a name, and a list without a known total never shows one.
func TestAdvisoryListsNeverSplitNamesOrInventTotals(t *testing.T) {
	f := newAdvisoryFixture(t, outputviews.DefaultMaxSessionOutputBytes)
	// knownTotal reports whether the data carries a total apart from the list.
	type listShape struct {
		code       string
		data       func(items []string, total int, complete bool) map[string]any
		knownTotal bool
	}
	shapes := []listShape{
		{toolrejection.GrepStoppedFilesCode, func(items []string, total int, complete bool) map[string]any {
			return map[string]any{"grep_stopped_inputs": items, "grep_stopped_count": total, "grep_stopped_inputs_complete": complete}
		}, true},
		{"SYNTAX_CHECK_OVERRIDDEN", func(items []string, total int, complete bool) map[string]any {
			return map[string]any{"paths": items, "paths_total": total, "paths_complete": complete}
		}, true},
		{"OPTIONAL_PROTECTED_READ_WITHHELD", func(items []string, _ int, complete bool) map[string]any {
			return map[string]any{"paths": items, "optional_read_paths_complete": complete}
		}, false},
	}
	for _, shape := range shapes {
		for _, width := range []string{"x", "界"} {
			for _, nameRunes := range []int{4, 300} {
				for _, count := range []int{1, 3, 40, guidance.MaxAdvisoryProducerListItems} {
					for _, complete := range []bool{true, false} {
						items := make([]string, count)
						for i := range items {
							items[i] = fmt.Sprintf("F%03d_", i) + strings.Repeat(width, nameRunes)
						}
						total := count
						if !complete {
							total = count + 777
						}
						id := fmt.Sprintf("%s-%s-%d-%d-%t", shape.code, width, nameRunes, count, complete)
						res := &oar.PipelineResult{Enforced: true, Decision: &oar.Decision{
							Effect: oarcore.EffectWarn, Code: shape.code, Category: "informational",
							Data: shape.data(items, total, complete),
							Copy: map[string]string{"message": "Listed items", "what": "Items: " + strings.Join(items, ", ") + "."},
						}}
						ctx := guidance.WithAdvisoryDeliveryMeta(reachCtx(t.Context(), []string{"wait"}, false, nil), guidance.AdvisoryDeliveryMeta{
							SessionID: f.sessionID, ProjectID: f.projectID, ToolName: "command", ToolCallID: "call-" + id, OccurrenceKey: "occ-" + id,
							Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
						})
						got, _ := f.svc.DeliverPostToolResult(ctx, oar.AnchorToolPost, "ok", res)
						delta := strings.TrimPrefix(got, "ok")
						if len(delta) > guidance.OptionalPostInvokeCeiling("") {
							t.Fatalf("%s: delivery %d bytes over the ceiling", id, len(delta))
						}
						for i, item := range items {
							if strings.Contains(delta, fmt.Sprintf("F%03d_", i)) && !strings.Contains(delta, item) {
								t.Fatalf("%s: item %d shown in part:\n%s", id, i, delta)
							}
						}
						if !complete && !shape.knownTotal && strings.Contains(delta, strconv.Itoa(total)) {
							t.Fatalf("%s: incomplete list shows invented total %d:\n%s", id, total, delta)
						}
					}
				}
			}
		}
	}
}
