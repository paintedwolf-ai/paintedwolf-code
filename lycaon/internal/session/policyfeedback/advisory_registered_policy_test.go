package policyfeedback_test

import (
	"fmt"
	"os"
	"path/filepath"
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
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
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
					res := &oar.PipelineResult{Enforced: true, Decision: &oar.Decision{Effect: oarcore.EffectWarn, Code: r.Code, Category: r.Category, Emit: r.Emit, Copy: copyMap}}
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
					if len(delta) > ceiling || !utf8.ValidString(delta) || !strings.HasSuffix(delta, "\nCode: "+r.Code.String()) {
						t.Fatalf("%s: bounded delivery %d bytes over ceiling %d or framing lost:\n%s", label, len(delta), ceiling, delta)
					}
					path, _ := facts.FeedbackFor(r.Code).Details["advisory_output_path"].(string)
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

// Over every optional policy, with and without a list, and every statement a
// producer can make about that list: the retained detail is called complete
// exactly when the policy reads no list or its producer said the list is whole,
// and a bounded delivery never shows part of an item.
func TestAdvisoryDetailIsCompleteOnlyWhenItsProducerSaysSo(t *testing.T) {
	f := newAdvisoryFixture(t, outputviews.DefaultMaxSessionOutputBytes)
	const field = "items"
	statements := map[string]func(items []string) map[string]any{
		"none":    func(items []string) map[string]any { return map[string]any{field: items} },
		"unnamed": func([]string) map[string]any { return nil },
		"whole": func(items []string) map[string]any {
			data := map[string]any{}
			guidance.StateList(data, field, items, len(items))
			return data
		},
		"cut": func(items []string) map[string]any {
			data := map[string]any{}
			guidance.StateList(data, field, items, len(items)+777)
			return data
		},
		"uncounted": func(items []string) map[string]any {
			data := map[string]any{}
			guidance.StateList(data, field, items, guidance.UnknownListTotal)
			return data
		},
	}
	classes := map[bool]int{}
	for _, rule := range stockPostInvokeWarnRules(t) {
		if !guidance.IsOptionalPostInvokeWarn(rule.Anchor, string(rule.Effect), rule.Category, rule.Emit) {
			continue
		}
		classes[rule.ReadsList]++
		for _, width := range []string{"x", "界", "a; b, "} {
			for _, nameRunes := range []int{4, 300} {
				for _, count := range []int{1, 3, 40, guidance.MaxAdvisoryProducerListItems} {
					items := make([]string, count)
					for i := range items {
						items[i] = fmt.Sprintf("F%03d_", i) + strings.Repeat(width, nameRunes)
					}
					for statement, data := range statements {
						id := fmt.Sprintf("%s-%s-%d-%d-%s", rule.ID, width, nameRunes, count, statement)
						res := &oar.PipelineResult{Enforced: true, Decision: &oar.Decision{
							Effect: rule.Effect, Code: rule.Code, Category: rule.Category, Emit: rule.Emit, ReadsList: rule.ReadsList,
							Data: data(items),
							Copy: map[string]string{"message": "Listed items", "what": "Items: " + strings.Join(items, ", ") + ".", "why": strings.Repeat("reason ", 100)},
						}}
						ctx := guidance.WithAdvisoryDeliveryMeta(reachCtx(t.Context(), []string{"wait"}, false, nil), guidance.AdvisoryDeliveryMeta{
							SessionID: f.sessionID, ProjectID: f.projectID, ToolName: "command", ToolCallID: "call-" + id, OccurrenceKey: "occ-" + id,
							Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
						})
						got, facts := f.svc.DeliverPostToolResult(ctx, oar.AnchorToolPost, "ok", res)
						delta := strings.TrimPrefix(got, "ok")
						if len(delta) > guidance.OptionalPostInvokeCeiling(rule.Emit) {
							t.Fatalf("%s: delivery %d bytes over the ceiling", id, len(delta))
						}
						for i, item := range items {
							if strings.Contains(delta, fmt.Sprintf("F%03d_", i)) && !strings.Contains(delta, item) {
								t.Fatalf("%s: item %d shown in part:\n%s", id, i, delta)
							}
						}
						if count*nameRunes > 40*4 {
							continue // the retention limit can cut the detail as well
						}
						complete, stated := facts.FeedbackFor(rule.Code).Details["advisory_detail_complete"].(bool)
						if want := !rule.ReadsList || statement == "whole"; !stated || complete != want {
							t.Fatalf("%s: detail complete = %t (stated %t), want %t", id, complete, stated, want)
						}
					}
				}
			}
		}
	}
	if classes[true] == 0 || classes[false] == 0 {
		t.Fatalf("optional policies: %d read a list, %d do not; both are required", classes[true], classes[false])
	}
}

// End-to-end through the real WriteTool EditorConfig producer and policyfeedback
// delivery: delimiter-bearing, whitespace, and multibyte filenames with multiple
// violations per file preserve whole item boundaries, accurate entry totals,
// complete vs partial retention, and reachable @output/ pointers.
func TestEditorConfigRealProducerAndDeliveryPreserveItemBoundaries(t *testing.T) {
	f := newAdvisoryFixture(t, outputviews.DefaultMaxSessionOutputBytes)
	workDir := t.TempDir()
	testutil.FailErr(t, "write .editorconfig", os.WriteFile(filepath.Join(workDir, ".editorconfig"),
		[]byte("root = true\n[*.py]\nindent_style = space\nindent_size = 4\ntrim_trailing_whitespace = true\n"), 0o644))

	boundary := sandbox.NewBoundary(
		sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true},
		[]sandbox.ToolProfile{{ID: "implement", Tools: map[string]bool{"write": true}}},
	)
	writeTool := &native.WriteTool{Boundary: boundary}
	content := "def f():\n    x = 1\n\t\n    return x\n"

	// Produce real multi-violation EditorConfig mismatches on delimiter-bearing,
	// whitespace-bearing, and multibyte paths in one invocation.
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots:               []projectroot.RootRef{{ID: "r1", Path: workDir, Label: "root", IsPrimary: true}},
			ActiveRootID:        "r1",
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	specialPaths := []string{
		"a, b; c.py",
		" lead; space, name.py",
		"日本語/x; y, z.py",
	}
	for i := range 20 {
		rel := fmt.Sprintf("packages/service/a, b; module_%02d.py", i)
		if i < len(specialPaths) {
			rel = specialPaths[i]
		}
		_, err := writeTool.Run(t.Context(), map[string]any{"path": rel, "content": content}, tctx)
		testutil.FailErr(t, "write "+rel, err)
	}
	details := tctx.Effects.Out.Facts.FeedbackFor(policycode.EditorconfigMismatch).Details
	wantEntries, _ := details["editorconfig_entries"].([]string)
	if len(wantEntries) != 40 {
		t.Fatalf("producer emitted %d entries, want 40 (2 violations × 20 files)", len(wantEntries))
	}
	if stated := guidance.StatedList(details); stated.Total != 40 || !stated.Complete {
		t.Fatalf("producer stated total %d, complete %t; want 40 and complete", stated.Total, stated.Complete)
	}
	if filesTotal, _ := details["editorconfig_files_total"].(int); filesTotal != 20 {
		t.Fatalf("editorconfig_files_total = %d, want 20", filesTotal)
	}
	wantFirstInline := guidance.SanitizeInlineDisplayToken(wantEntries[0])
	if !strings.HasPrefix(wantFirstInline, "a, b; c.py:") {
		t.Fatalf("first structured entry lost hostile delimiter-bearing filename: %q", wantFirstInline)
	}

	for _, withReader := range []bool{true, false} {
		label := fmt.Sprintf("real-producer-reader-%t", withReader)
		res := &oar.PipelineResult{
			Enforced: true,
			Decision: &oar.Decision{
				Effect:    oarcore.EffectWarn,
				Code:      policycode.EditorconfigMismatch,
				Category:  "informational",
				ReadsList: true,
				Data:      details,
				Copy: map[string]string{
					"message": "Written lines break project EditorConfig rules",
					"what":    "Lines written to " + details["path"].(string) + " break EditorConfig.",
					"cause":   "Offending lines: " + details["editorconfig_lines"].(string),
				},
			},
		}
		baseCtx := reachCtx(t.Context(), []string{"wait"}, false, nil)
		if withReader {
			baseCtx = reachCtx(t.Context(), []string{"command"}, true, nil)
		}
		ctx := guidance.WithAdvisoryDeliveryMeta(baseCtx, guidance.AdvisoryDeliveryMeta{
			SessionID: f.sessionID, ProjectID: f.projectID, ToolName: "write",
			ToolCallID: "call-" + label, OccurrenceKey: "occ-" + label, SessionOutputDir: f.outputDir,
			Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
		})
		got, facts := f.svc.DeliverPostToolResult(ctx, oar.AnchorToolPost, "ok", res)
		delta := strings.TrimPrefix(got, "ok")
		if len(delta) > guidance.MaxOptionalPostInvokeWarnBytes {
			t.Fatalf("%s: delta %d bytes over ceiling", label, len(delta))
		}
		// Unconditionally verify a nonempty whole hostile item survived inline delivery
		// and structured totals/completeness match authoritative producer data.
		if !strings.Contains(delta, wantFirstInline) {
			t.Fatalf("%s: inline delivery lost or split whole hostile entry %q:\n%s", label, wantFirstInline, delta)
		}
		fb := facts.FeedbackFor(policycode.EditorconfigMismatch)
		if complete, _ := fb.Details["advisory_detail_complete"].(bool); !complete {
			t.Fatalf("%s: expected complete retention, got details=%+v", label, fb.Details)
		}
		if stated := guidance.StatedList(fb.Details); stated.Total != 40 || !stated.Complete {
			t.Fatalf("%s: delivered total %d, complete %t; want 40 and complete", label, stated.Total, stated.Complete)
		}
		if gotFilesTotal, _ := fb.Details["editorconfig_files_total"].(int); gotFilesTotal != 20 {
			t.Fatalf("%s: delivered editorconfig_files_total = %d, want 20", label, gotFilesTotal)
		}
		outPath, _ := fb.Details["advisory_output_path"].(string)
		if withReader {
			if !strings.HasPrefix(outPath, "@output/results/") || !strings.Contains(delta, outPath) {
				t.Fatalf("%s: reachable @output/ pointer missing: outPath=%q delta=%s", label, outPath, delta)
			}
			rel := strings.TrimPrefix(outPath, "@output/")
			retainedBytes, err := os.ReadFile(filepath.Join(f.outputDir, filepath.FromSlash(rel)))
			testutil.FailErr(t, "read retained detail", err)
			retained := string(retainedBytes)
			for _, entry := range wantEntries {
				wantToken := guidance.SanitizeInlineDisplayToken(entry)
				if !strings.Contains(retained, wantToken) {
					t.Fatalf("%s: retained detail missing whole entry %q:\n%s", label, wantToken, retained)
				}
			}
		} else if strings.Contains(delta, "@output/") {
			t.Fatalf("%s: unreachable @output/ pointer advertised:\n%s", label, delta)
		}
	}
}
