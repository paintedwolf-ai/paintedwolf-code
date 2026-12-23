package promptsource_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/promptsource"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubProfiles struct{}

func (stubProfiles) PromptToolProfile(context.Context, *api.Session) (string, error) {
	return "implement", nil
}

type stubActiveTools struct{}

func (stubActiveTools) Active(string) map[string]bool { return map[string]bool{} }

type stubSurface struct{}

func (stubSurface) PromptTurnSurfaceID(string) string { return "" }

// Over every order of raised optional warnings, fitting and overflowing, the
// tool result renders exactly one of them within the inline ceiling, the policy
// order (not the raised order) picks it, every raised code stays in the facts,
// and an overflowing winner's retained detail resolves through its recall handle.
func TestEnrichToolDeliversOnePolicyOrderedWinnerOverRaisedOrders(t *testing.T) {
	h := newEnrichAdvisoryHarness(t)
	grep := func(n int) func(guidance.ToolResultFacts) guidance.ToolResultFacts {
		inputs := make([]string, n)
		for i := range inputs {
			inputs[i] = fmt.Sprintf("pkg/sub_%02d/file_long_name_for_overflow_%02d.go:%d", i, i, i+1)
		}
		return func(f guidance.ToolResultFacts) guidance.ToolResultFacts {
			return f.WithFeedback(policycode.GrepStoppedFiles, map[string]any{
				"grep_input_path": inputs[0], "grep_stop_line": 1, "grep_stop_resource": "regex_work_steps",
				"grep_lines_emitted_before_stop": 5, "grep_stopped_count": n, "grep_stopped_inputs": inputs,
				"grep_searched_files": 100, "grep_matched_files": 12,
			}, nil)
		}
	}
	editorconfig := func(f guidance.ToolResultFacts) guidance.ToolResultFacts {
		return f.WithFeedback(policycode.EditorconfigMismatch, map[string]any{
			"path": "app.go", "editorconfig_rules": []string{"trim_trailing_whitespace"}, "editorconfig_lines": "app.go:1 trim_trailing_whitespace",
			"editorconfig_paths": []string{"app.go"}, "editorconfig_files_total": 1,
			"editorconfig_entries": []string{"app.go:1 trim_trailing_whitespace"}, "editorconfig_entries_total": 1, "editorconfig_entries_complete": true,
		}, nil)
	}
	raisers := map[string]func(guidance.ToolResultFacts) guidance.ToolResultFacts{
		"grep_fits": grep(1), "grep_overflows": grep(30), "editorconfig": editorconfig,
	}
	orders := [][]string{
		{"grep_fits"}, {"grep_overflows"}, {"editorconfig"},
		{"grep_fits", "editorconfig"}, {"editorconfig", "grep_fits"},
		{"grep_overflows", "editorconfig"}, {"editorconfig", "grep_overflows"},
	}
	recallSvc := recall.NewService(h.sqlDB, h.dataDir)
	winners := map[string]policycode.Code{}
	retained := false
	const stdout = "matched line 1\n"
	for n, order := range orders {
		raised := guidance.ToolResultFacts{}
		for _, name := range order {
			raised = raisers[name](raised)
		}
		label := strings.Join(order, "+")
		delivered, facts := h.toolResults.EnrichTool(h.ctx(t, fmt.Sprintf("order-%d", n)), h.sess, "command", map[string]any{"command": "grep foo ."}, stdout, raised, nil, 1)
		if !strings.HasPrefix(delivered, stdout+"\n") || len(delivered)-len(stdout) > guidance.MaxOptionalPostInvokeWarnBytes {
			t.Fatalf("%s: delivered %d bytes past stdout:\n%s", label, len(delivered)-len(stdout), delivered)
		}
		var rendered []policycode.Code
		for _, code := range raised.Codes {
			if !facts.HasCode(code) {
				t.Fatalf("%s: raised %s missing from facts %v", label, code, facts.Codes)
			}
			if facts.RenderedCode(code) {
				rendered = append(rendered, code)
			}
		}
		if len(rendered) != 1 {
			t.Fatalf("%s: rendered %v, want exactly one", label, rendered)
		}
		key := strings.Join(slices.Sorted(slices.Values(order)), "+")
		if prev, ok := winners[key]; ok && prev != rendered[0] {
			t.Fatalf("%s: winner %s depends on raised order (other order chose %s)", label, rendered[0], prev)
		}
		winners[key] = rendered[0]
		if handle, _ := facts.FeedbackFor(rendered[0]).Details["advisory_evidence_handle"].(string); handle != "" {
			retained = true
			res, err := recallSvc.Answer(t.Context(), recall.Request{Query: "handle:" + handle, Caller: recall.Caller{SessionID: h.sess.ID, ProjectID: h.projectID}})
			testutil.FailErr(t, label+" recall handle", err)
			if res.Resolution != recall.ResolutionMatched || len(res.Hits) != 1 {
				t.Fatalf("%s: recall %s = %+v, want one match", label, handle, res)
			}
		}
	}
	if !retained {
		t.Fatal("no order retained overflow detail")
	}
}

type enrichAdvisoryHarness struct {
	dataDir     string
	sqlDB       *db.Store
	sqlStore    *store.Repositories
	projectID   string
	sess        *api.Session
	outputDir   string
	views       *outputviews.Manager
	matcher     *secretmatch.Matcher
	fbSvc       *policyfeedback.Service
	toolResults *promptsource.ToolResults
	reach       toolreach.Request
}

func newEnrichAdvisoryHarness(t *testing.T) *enrichAdvisoryHarness {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	moduleRoot := configlayout.FindModuleRoot()
	repoRoot := filepath.Dir(moduleRoot)
	testutil.FailErr(t, "install anchor catalog", anchorcatalog.InstallBundled())
	testutil.FailErr(t, "install OAR declaration", oar.InstallEngineDeclarationBundled(filepath.Join(repoRoot, "schemas")))

	catalog, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "load bundled catalog", err)
	loader, err := oar.NewLoader(filepath.Join(repoRoot, "schemas"))
	testutil.FailErr(t, "new OAR loader", err)
	loader.SetDetectors(oar.HostDetectors(nil))
	rs, err := loader.LoadEffectivePolicyWithCatalog(catalog)
	testutil.FailErr(t, "load effective policy", err)
	pipeline := oar.NewGuardPipeline(rs, loader, nil)
	pipeline.EnableAnchor(oar.AnchorToolPost)

	dataDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	projectID := testdbseed.DefaultProjectID
	testdbseed.InsertProjectRoot(t, sqlDB, projectID, dataDir)
	sqlStore := store.NewSQL(sqlDB)
	sqlStore.SetDataDir(dataDir)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture: api.SessionPostureBuild, ProjectID: projectID,
	}, projectID)
	testutil.FailErr(t, "create session", err)
	dirs, err := scratch.New(dataDir).Ensure(sess.ID)
	testutil.FailErr(t, "ensure session dirs", err)

	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build secret matcher", err)
	views := outputviews.New(sqlDB, dataDir, outputviews.DefaultMaxSessionOutputBytes, nil)
	fbSvc := policyfeedback.New()
	fbSvc.SetRenderer(oar.NewRenderer(nil, nil))
	fbSvc.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
		DataDir:                dataDir,
		OutputViews:            views,
		CommitAdvisoryEvidence: sqlStore.Evidence.CommitAdvisoryDetail,
		ScreenText: func(ctx context.Context, _ string, text string) (string, error) {
			return matcher.RedactString(ctx, text), nil
		},
	})
	pfSvc := policyfacts.New(stubProfiles{})
	pfSvc.SetPipeline(pipeline)
	pfSvc.SetSurface(stubSurface{})
	pfSvc.SetSources(sqlStore.Sessions, sqlStore.Evidence, nil, fbSvc, stubActiveTools{})

	offered := []string{"command", "recall"}
	reach := toolreach.Offered(offered).
		WithPrograms(func(name string) bool { return name == "cat" }).
		WithSchemas(map[string]map[string]any{
			"recall": {"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
		})
	return &enrichAdvisoryHarness{
		dataDir: dataDir, sqlDB: sqlDB, sqlStore: sqlStore, projectID: projectID,
		sess: sess, outputDir: dirs.Output, views: views, matcher: matcher,
		fbSvc: fbSvc, toolResults: &promptsource.ToolResults{Policy: pfSvc}, reach: reach,
	}
}

func (h *enrichAdvisoryHarness) ctx(t *testing.T, occ string) context.Context {
	t.Helper()
	return guidance.WithAdvisoryDeliveryMeta(toolreach.WithRequest(t.Context(), h.reach), guidance.AdvisoryDeliveryMeta{
		SessionID: h.sess.ID, ProjectID: h.projectID, ToolName: "command", ToolCallID: "call-" + occ, OccurrenceKey: "occ-" + occ,
		Revision: "rev-1", SessionOutputDir: h.outputDir, Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})
}

func TestEnrichToolReplacesMatchingFeedbackByTrustedIdentityAndScreensSubjects(t *testing.T) {
	const syntheticSecret = "ghp_a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6q7r8"
	h := newEnrichAdvisoryHarness(t)
	sess, toolResults, fbSvc := h.sess, h.toolResults, h.fbSvc
	dataDir, views, sqlStore, matcher := h.dataDir, h.views, h.sqlStore, h.matcher
	mkCtx := func(occ string) context.Context { return h.ctx(t, occ) }

	assertNoSecretInFeedback := func(t *testing.T, label, out string, feedback []api.ToolFeedback) {
		t.Helper()
		if strings.Contains(out, syntheticSecret) {
			t.Fatalf("%s leaked raw secret in inline output:\n%s", label, out)
		}
		rawJSON, err := json.Marshal(feedback)
		testutil.FailErr(t, label+" marshal feedback", err)
		if strings.Contains(string(rawJSON), syntheticSecret) {
			t.Fatalf("%s leaked raw secret in serialized feedback:\n%s", label, string(rawJSON))
		}
		for _, item := range feedback {
			if item.Subject != nil && (strings.Contains(item.Subject.Kind, syntheticSecret) || strings.Contains(item.Subject.ID, syntheticSecret)) {
				t.Fatalf("%s leaked raw secret in Subject fields: %+v", label, item.Subject)
			}
		}
	}

	// 1. Small (within-budget) warning where Subject exists ONLY on ToolFeedback
	// (NOT duplicated into Details), alongside an unaffected nil-subject sibling:
	// replaces only the matching non-nil subject entry in place and screens its Subject.
	smallSubject := &api.FeedbackSubject{Kind: "file", ID: "/tmp/" + syntheticSecret + ".go"}
	smallRaised := guidance.ToolResultFacts{}.
		WithFeedback(policycode.GrepStoppedFiles, map[string]any{
			"grep_input_path":                smallSubject.ID,
			"grep_stop_line":                 1,
			"grep_stop_resource":             "regex_work_steps",
			"grep_lines_emitted_before_stop": 0,
			"grep_stopped_count":             1,
			"grep_stopped_inputs":            []string{smallSubject.ID + ":1"},
			"grep_searched_files":            2,
			"grep_matched_files":             1,
		}, smallSubject).
		WithFeedback(policycode.GrepStoppedFiles, map[string]any{
			"note": "nil-subject sibling must stay untouched",
		}, nil)
	smallOut, smallFacts := toolResults.EnrichTool(mkCtx("small"), sess, "command", map[string]any{"command": "grep x ."}, "ok\n", smallRaised, nil, 1)
	if len(smallFacts.Feedback) != 2 {
		t.Fatalf("small within-budget screen expected 2 entries (replaced primary + untouched nil-subject sibling), got %d: %+v", len(smallFacts.Feedback), smallFacts.Feedback)
	}
	if smallFacts.Feedback[0].Subject == nil || smallFacts.Feedback[0].Subject.Kind != "file" {
		t.Fatalf("primary screened subject missing: %+v", smallFacts.Feedback[0].Subject)
	}
	if smallFacts.Feedback[1].Subject != nil || smallFacts.Feedback[1].Details["note"] != "nil-subject sibling must stay untouched" {
		t.Fatalf("nil-subject sibling was incorrectly replaced or altered: %+v", smallFacts.Feedback[1])
	}
	assertNoSecretInFeedback(t, "small within-budget EnrichTool", smallOut, smallFacts.Feedback)

	// 2. Overflowing warning with TWO same-code entries for DIFFERENT subjects
	// (Subject ONLY on ToolFeedback, NOT in Details): replaces only the matching
	// subject in place and preserves the unaffected sibling occurrence & order.
	longInputs := make([]string, 30)
	for i := range longInputs {
		longInputs[i] = fmt.Sprintf("pkg/sub_%02d/%s.go:%d", i, syntheticSecret, i+1)
	}
	primarySubj := &api.FeedbackSubject{Kind: "file", ID: "primary.go"}
	siblingSubj := &api.FeedbackSubject{Kind: "file", ID: "sibling.go"}
	multiRaised := guidance.ToolResultFacts{}.
		WithFeedback(policycode.GrepStoppedFiles, map[string]any{
			"grep_input_path":                longInputs[0],
			"grep_stop_line":                 1,
			"grep_stop_resource":             "regex_work_steps",
			"grep_lines_emitted_before_stop": 2,
			"grep_stopped_count":             len(longInputs),
			"grep_stopped_inputs":            longInputs,
			"grep_searched_files":            50,
			"grep_matched_files":             5,
		}, primarySubj).
		WithFeedback(policycode.GrepStoppedFiles, map[string]any{
			"note": "unaffected sibling occurrence",
		}, siblingSubj)
	overflowOut, overflowFacts := toolResults.EnrichTool(mkCtx("overflow"), sess, "command", map[string]any{"command": "grep x ."}, "ok\n", multiRaised, nil, 1)
	if len(overflowFacts.Feedback) != 2 {
		t.Fatalf("expected 2 feedback entries (replaced primary + preserved sibling), got %d: %+v", len(overflowFacts.Feedback), overflowFacts.Feedback)
	}
	if overflowFacts.Feedback[0].Subject == nil || overflowFacts.Feedback[0].Subject.ID != "primary.go" {
		t.Fatalf("primary feedback subject/order changed: %+v", overflowFacts.Feedback[0])
	}
	if overflowFacts.Feedback[0].Details["advisory_output_path"] == nil {
		t.Fatalf("primary feedback missing overflow retention details: %+v", overflowFacts.Feedback[0].Details)
	}
	if overflowFacts.Feedback[1].Subject == nil || overflowFacts.Feedback[1].Subject.ID != "sibling.go" || overflowFacts.Feedback[1].Details["note"] != "unaffected sibling occurrence" {
		t.Fatalf("unaffected sibling occurrence was dropped or altered: %+v", overflowFacts.Feedback[1])
	}
	assertNoSecretInFeedback(t, "overflow EnrichTool", overflowOut, overflowFacts.Feedback)

	// 3. Screening unavailable with Subject ONLY on ToolFeedback: replaces the
	// matching raw entry with fail-closed details AND nil Subject while preserving
	// the unaffected nil-subject sibling.
	fbSvc.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
		DataDir:                dataDir,
		OutputViews:            views,
		CommitAdvisoryEvidence: sqlStore.Evidence.CommitAdvisoryDetail,
		ScreenText:             nil,
	})
	unavailOut, unavailFacts := toolResults.EnrichTool(mkCtx("unavail"), sess, "command", map[string]any{"command": "grep x ."}, "ok\n", smallRaised, nil, 1)
	if len(unavailFacts.Feedback) != 2 {
		t.Fatalf("fail-closed EnrichTool expected 2 entries (replaced primary + preserved sibling), got %d: %+v", len(unavailFacts.Feedback), unavailFacts.Feedback)
	}
	if unavailFacts.Feedback[0].Subject != nil {
		t.Fatalf("fail-closed EnrichTool reintroduced Subject from unscreened ToolFeedback: %+v", unavailFacts.Feedback[0].Subject)
	}
	if unavailFacts.Feedback[0].Details["advisory_detail_unavailable_reason"] != "screening_unavailable" {
		t.Fatalf("expected screening_unavailable, got %+v", unavailFacts.Feedback[0].Details)
	}
	if unavailFacts.Feedback[1].Details["note"] != "nil-subject sibling must stay untouched" {
		t.Fatalf("fail-closed EnrichTool altered unaffected sibling: %+v", unavailFacts.Feedback[1])
	}
	assertNoSecretInFeedback(t, "fail-closed EnrichTool", unavailOut, unavailFacts.Feedback)

	// 4. Inverse shape: selected raised entry has nil Subject on ToolFeedback
	// while Details carries "subject" matching a later sibling's Subject.
	// Replacement identity MUST use the nil original Subject (index 0) and
	// MUST NOT replace the sibling (index 1).
	fbSvc.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
		DataDir:                dataDir,
		OutputViews:            views,
		CommitAdvisoryEvidence: sqlStore.Evidence.CommitAdvisoryDetail,
		ScreenText: func(ctx context.Context, _ string, text string) (string, error) {
			return matcher.RedactString(ctx, text), nil
		},
	})
	inverseRaised := guidance.ToolResultFacts{}.
		WithFeedback(policycode.GrepStoppedFiles, map[string]any{
			"subject":                        map[string]any{"kind": "file", "id": "sibling.go"},
			"grep_input_path":                "/tmp/" + syntheticSecret + ".go",
			"grep_stop_line":                 1,
			"grep_stop_resource":             "regex_work_steps",
			"grep_lines_emitted_before_stop": 0,
			"grep_stopped_count":             1,
			"grep_stopped_inputs":            []string{"/tmp/" + syntheticSecret + ".go:1"},
			"grep_searched_files":            2,
			"grep_matched_files":             1,
		}, nil).
		WithFeedback(policycode.GrepStoppedFiles, map[string]any{
			"note": "sibling with matching Details.subject must stay untouched",
		}, siblingSubj)
	invOut, invFacts := toolResults.EnrichTool(mkCtx("inverse"), sess, "command", map[string]any{"command": "grep x ."}, "ok\n", inverseRaised, nil, 1)
	if len(invFacts.Feedback) != 2 {
		t.Fatalf("inverse EnrichTool expected 2 entries, got %d: %+v", len(invFacts.Feedback), invFacts.Feedback)
	}
	if invFacts.Feedback[1].Subject == nil || invFacts.Feedback[1].Subject.ID != "sibling.go" || invFacts.Feedback[1].Details["note"] != "sibling with matching Details.subject must stay untouched" {
		t.Fatalf("inverse EnrichTool wrongly replaced sibling instead of nil-subject primary: %+v", invFacts.Feedback)
	}
	assertNoSecretInFeedback(t, "inverse EnrichTool", invOut, invFacts.Feedback)
}
