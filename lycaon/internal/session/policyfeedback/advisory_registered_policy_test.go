package policyfeedback_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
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
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
		{toolrejection.EditorConfigMismatchCode, func(items []string, total int, complete bool) map[string]any {
			return map[string]any{
				"editorconfig_entries":          items,
				"editorconfig_entries_total":    total,
				"editorconfig_entries_complete": complete,
				"editorconfig_lines":            strings.Join(items, "; "),
			}
		}, true},
		{toolrejection.SourceAnalysisUnavailableCode, func(items []string, total int, _ bool) map[string]any {
			return map[string]any{
				"parse_paths":         items,
				"parse_failure_count": total,
			}
		}, true},
		{toolrejection.SecretReferenceNotResolvedCode, func(items []string, total int, complete bool) map[string]any {
			places := make([]map[string]any, len(items))
			for i, item := range items {
				places[i] = map[string]any{"kind": "file", "path": item, "count": 2}
			}
			omitted := 0
			if !complete {
				omitted = max(total-len(items), 1)
			}
			return map[string]any{
				"secret_unresolved_places":         places,
				"secret_unresolved_places_total":   total,
				"secret_unresolved_places_omitted": omitted,
			}
		}, true},
	}

	// Verify closure: every case handled by extractAdvisoryList in advisory_bound.go
	// must be covered here, and every covered code must exist in the stock OAR catalog.
	fset := token.NewFileSet()
	boundAST, err := parser.ParseFile(fset, "advisory_bound.go", nil, 0)
	testutil.FailErr(t, "parse advisory_bound.go", err)
	switchCases := 0
	ast.Inspect(boundAST, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "extractAdvisoryList" {
			return true
		}
		ast.Inspect(fn.Body, func(inner ast.Node) bool {
			if cc, ok := inner.(*ast.CaseClause); ok && len(cc.List) > 0 {
				switchCases += len(cc.List)
			}
			return true
		})
		return false
	})
	if switchCases != len(shapes) {
		t.Fatalf("extractAdvisoryList has %d code cases, test shapes cover %d; add new list-bearing codes to this invariant", switchCases, len(shapes))
	}
	registeredCodes := map[string]bool{}
	for _, r := range stockPostInvokeWarnRules(t) {
		registeredCodes[r.ID] = true
	}
	for _, shape := range shapes {
		if !registeredCodes[shape.code] {
			t.Fatalf("advisory list code %q is not registered in the stock tool.post_invoke warn catalog", shape.code)
		}
	}

	for _, shape := range shapes {
		for _, width := range []string{"x", "界", "a; b, "} {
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

// End-to-end through the real WriteTool EditorConfig producer and policyfeedback
// delivery: delimiter-bearing, whitespace, and multibyte filenames with multiple
// violations per file preserve whole item boundaries, accurate entry totals,
// complete vs partial retention, and reachable @output/ pointers; legacy
// display-only editorconfig_lines without structured boundaries is treated as
// opaque and never split on "; ".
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
	details := tctx.Effects.Out.Facts.FeedbackFor(toolrejection.EditorConfigMismatchCode).Details
	wantEntries, _ := details["editorconfig_entries"].([]string)
	if len(wantEntries) != 40 {
		t.Fatalf("producer emitted %d entries, want 40 (2 violations × 20 files)", len(wantEntries))
	}
	if entriesTotal, _ := details["editorconfig_entries_total"].(int); entriesTotal != 40 {
		t.Fatalf("editorconfig_entries_total = %d, want 40", entriesTotal)
	}
	if filesTotal, _ := details["editorconfig_files_total"].(int); filesTotal != 20 {
		t.Fatalf("editorconfig_files_total = %d, want 20", filesTotal)
	}
	if entriesComplete, _ := details["editorconfig_entries_complete"].(bool); !entriesComplete {
		t.Fatalf("editorconfig_entries_complete = %v, want true", entriesComplete)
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
				Effect:   oarcore.EffectWarn,
				Code:     toolrejection.EditorConfigMismatchCode,
				Category: "informational",
				Data:     details,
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
		fb := facts.FeedbackFor(toolrejection.EditorConfigMismatchCode)
		if complete, _ := fb.Details["advisory_detail_complete"].(bool); !complete {
			t.Fatalf("%s: expected complete retention, got details=%+v", label, fb.Details)
		}
		if gotEntriesTotal, _ := fb.Details["editorconfig_entries_total"].(int); gotEntriesTotal != 40 {
			t.Fatalf("%s: delivered editorconfig_entries_total = %d, want 40", label, gotEntriesTotal)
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

func TestEditorConfigLegacyOpaqueLinesDelivery(t *testing.T) {
	f := newAdvisoryFixture(t, outputviews.DefaultMaxSessionOutputBytes)
	// Legacy display-only editorconfig_lines without structured boundaries is
	// treated as opaque (incomplete, never split into list items).
	legacyLines := strings.Repeat("a, b; c.py:3 trim_trailing_whitespace; ", 30)
	legacyRes := &oar.PipelineResult{
		Enforced: true,
		Decision: &oar.Decision{
			Effect:   oarcore.EffectWarn,
			Code:     toolrejection.EditorConfigMismatchCode,
			Category: "informational",
			Data:     map[string]any{"editorconfig_lines": legacyLines},
			Copy: map[string]string{
				"message": "Written lines break project EditorConfig rules",
				"what":    "Offending lines: " + legacyLines,
			},
		},
	}
	legacyCtx := guidance.WithAdvisoryDeliveryMeta(reachCtx(t.Context(), []string{"command"}, true, nil), guidance.AdvisoryDeliveryMeta{
		SessionID: f.sessionID, ProjectID: f.projectID, ToolName: "write",
		ToolCallID: "call-legacy-ec", OccurrenceKey: "occ-legacy-ec", SessionOutputDir: f.outputDir,
		Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})
	legacyGot, legacyFacts := f.svc.DeliverPostToolResult(legacyCtx, oar.AnchorToolPost, "ok", legacyRes)
	legacyDelta := strings.TrimPrefix(legacyGot, "ok")
	if len(legacyDelta) > guidance.MaxOptionalPostInvokeWarnBytes {
		t.Fatalf("legacy delta %d bytes over ceiling", len(legacyDelta))
	}
	legacyFB := legacyFacts.FeedbackFor(toolrejection.EditorConfigMismatchCode)
	if complete, _ := legacyFB.Details["advisory_detail_complete"].(bool); complete {
		t.Fatalf("opaque legacy editorconfig_lines must not claim complete retention: %+v", legacyFB.Details)
	}
	outPath, _ := legacyFB.Details["advisory_output_path"].(string)
	retainedLegacyBytes, err := os.ReadFile(filepath.Join(f.outputDir, filepath.FromSlash(strings.TrimPrefix(outPath, "@output/"))))
	testutil.FailErr(t, "read legacy retained detail", err)
	retainedLegacy := string(retainedLegacyBytes)
	for _, fabricated := range []string{"\n- a, b", "\n- c.py:3 trim_trailing_whitespace"} {
		if strings.Contains(retainedLegacy, fabricated) {
			t.Fatalf("opaque legacy editorconfig_lines fabricated split list item %q:\n%s", fabricated, retainedLegacy)
		}
	}
}
