package promptsource_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/outputviews"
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
	"github.com/lycaon/lycaon/internal/toolrejection"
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

func TestEnrichToolBoundsOverflowingPostInvokeWarnAndPreservesWinningDecision(t *testing.T) {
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

	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build secret matcher", err)
	views := outputviews.New(sqlDB, dataDir, outputviews.DefaultMaxSessionOutputBytes)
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

	toolResults := &promptsource.ToolResults{Policy: pfSvc}

	inputs := make([]string, 30)
	for i := range inputs {
		inputs[i] = fmt.Sprintf("pkg/sub_%02d/file_long_name_for_overflow_%02d.go:%d", i, i, i+1)
	}
	raised := guidance.ToolResultFacts{}.WithFeedback(toolrejection.GrepStoppedFilesCode, map[string]any{
		"grep_input_path":                inputs[0],
		"grep_stop_line":                 1,
		"grep_stop_resource":             "regex_work_steps",
		"grep_lines_emitted_before_stop": 5,
		"grep_stopped_count":             len(inputs),
		"grep_stopped_inputs":            inputs,
		"grep_searched_files":            100,
		"grep_matched_files":             12,
	}, nil)

	offered := []string{"command", "recall"}
	reach := toolreach.Offered(offered).
		WithPrograms(func(name string) bool { return name == "cat" }).
		WithSchemas(map[string]map[string]any{
			"recall": {
				"type": "object",
				"properties": map[string]any{
					"query":  map[string]any{"type": "string"},
					"window": map[string]any{"type": "object"},
				},
			},
		})
	ctx := toolreach.WithRequest(t.Context(), reach)
	ctx = guidance.WithAdvisoryDeliveryMeta(ctx, guidance.AdvisoryDeliveryMeta{
		SessionID:        sess.ID,
		ProjectID:        projectID,
		ToolName:         "command",
		ToolCallID:       "call-enrich-1",
		OccurrenceKey:    "occ-enrich-1",
		Revision:         "rev-enrich-1",
		SessionOutputDir: dirs.Output,
		Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})

	const stdout = "matched line 1\n"
	delivered, facts := toolResults.EnrichTool(ctx, sess, "command", map[string]any{"command": "grep foo ."}, stdout, raised, nil, 1)
	if !strings.HasPrefix(delivered, stdout+"\n") {
		t.Fatalf("EnrichTool mutated producer stdout: %q", delivered)
	}
	delta := delivered[len(stdout):]
	if len(delta) > guidance.MaxOptionalPostInvokeWarnBytes {
		t.Fatalf("EnrichTool delivered delta exceeded 600B: got %d bytes:\n%s", len(delta), delta)
	}
	if !facts.HasCode(toolrejection.GrepStoppedFilesCode) {
		t.Fatalf("expected %s winning decision, got %+v", toolrejection.GrepStoppedFilesCode, facts.Codes)
	}
	fb := facts.FeedbackFor(toolrejection.GrepStoppedFilesCode)
	outPath, _ := fb.Details["advisory_output_path"].(string)
	handle, _ := fb.Details["advisory_evidence_handle"].(string)
	if !strings.HasPrefix(outPath, "@output/results/") || handle != "advisory#1" {
		t.Fatalf("expected both sibling @output/ view and advisory#1 handle via EnrichTool, got outPath=%q handle=%q", outPath, handle)
	}

	// Verify the CT09 recall window resolves the handle minted through EnrichTool.
	startLine := 1
	winRes, err := recall.NewService(sqlDB, dataDir).Answer(t.Context(), recall.Request{
		Query:  "handle:" + handle,
		Caller: recall.Caller{SessionID: sess.ID, ProjectID: projectID},
		Window: &recall.WindowRequest{StartLine: &startLine},
	})
	testutil.FailErr(t, "recall window via EnrichTool", err)
	if winRes.Window == nil || winRes.Window.Status != recall.WindowStatusOK {
		t.Fatalf("recall window status = %+v, want ok", winRes.Window)
	}

	// Verify winning decision priority is preserved when two policies match:
	// EDITORCONFIG_MISMATCH precedes GREP_STOPPED_FILES in OAR Emit order.
	bothRaised := raised.WithFeedback(toolrejection.EditorConfigMismatchCode, map[string]any{
		"path":               "app.go",
		"editorconfig_rules": []string{"trim_trailing_whitespace"},
		"editorconfig_lines": "app.go:1 trim_trailing_whitespace",
	}, nil)
	_, bothFacts := toolResults.EnrichTool(ctx, sess, "command", map[string]any{"command": "grep foo ."}, stdout, bothRaised, nil, 1)
	if !bothFacts.RenderedCode(toolrejection.EditorConfigMismatchCode) || bothFacts.RenderedCode(toolrejection.GrepStoppedFilesCode) {
		t.Fatalf("OAR winning decision priority changed: rendered=%v", bothFacts.Codes)
	}
}

func TestEnrichToolReplacesMatchingFeedbackByTrustedIdentityAndScreensSubjects(t *testing.T) {
	const syntheticSecret = "ghp_a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6q7r8"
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

	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build secret matcher", err)
	views := outputviews.New(sqlDB, dataDir, outputviews.DefaultMaxSessionOutputBytes)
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
	toolResults := &promptsource.ToolResults{Policy: pfSvc}

	offered := []string{"command", "recall"}
	reach := toolreach.Offered(offered).
		WithPrograms(func(name string) bool { return name == "cat" }).
		WithSchemas(map[string]map[string]any{
			"recall": {"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}, "window": map[string]any{"type": "object"}}},
		})
	mkCtx := func(occ string) context.Context {
		return guidance.WithAdvisoryDeliveryMeta(toolreach.WithRequest(t.Context(), reach), guidance.AdvisoryDeliveryMeta{
			SessionID: sess.ID, ProjectID: projectID, ToolName: "command", ToolCallID: "call-" + occ, OccurrenceKey: "occ-" + occ,
			Revision: "rev-1", SessionOutputDir: dirs.Output, Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
		})
	}

	// 1. Small (within-budget) warning with synthetic sensitive details + sensitive subject:
	// replaces the matching raw raised entry in place without leaving a duplicate raw entry.
	smallSubject := &api.FeedbackSubject{Kind: "file", ID: "/tmp/" + syntheticSecret + ".go"}
	smallRaised := guidance.ToolResultFacts{}.WithFeedback(toolrejection.GrepStoppedFilesCode, map[string]any{
		"subject":                        map[string]any{"kind": "file", "id": smallSubject.ID},
		"grep_input_path":                smallSubject.ID,
		"grep_stop_line":                 1,
		"grep_stop_resource":             "regex_work_steps",
		"grep_lines_emitted_before_stop": 0,
		"grep_stopped_count":             1,
		"grep_stopped_inputs":            []string{smallSubject.ID + ":1"},
		"grep_searched_files":            2,
		"grep_matched_files":             1,
	}, smallSubject)
	smallOut, smallFacts := toolResults.EnrichTool(mkCtx("small"), sess, "command", map[string]any{"command": "grep x ."}, "ok\n", smallRaised, nil, 1)
	if len(smallFacts.Feedback) != 1 {
		t.Fatalf("small within-budget screen left duplicate raw feedback: len=%d %+v", len(smallFacts.Feedback), smallFacts.Feedback)
	}
	if strings.Contains(smallOut, syntheticSecret) || strings.Contains(fmt.Sprintf("%+v", smallFacts.Feedback), syntheticSecret) {
		t.Fatalf("small within-budget EnrichTool leaked raw secret:\nout=%s\nfb=%+v", smallOut, smallFacts.Feedback)
	}

	// 2. Overflowing warning with TWO same-code entries for DIFFERENT subjects:
	// replaces only the matching subject in place and preserves the unaffected sibling occurrence & order.
	longInputs := make([]string, 30)
	for i := range longInputs {
		longInputs[i] = fmt.Sprintf("pkg/sub_%02d/%s.go:%d", i, syntheticSecret, i+1)
	}
	primarySubj := &api.FeedbackSubject{Kind: "file", ID: "primary.go"}
	siblingSubj := &api.FeedbackSubject{Kind: "file", ID: "sibling.go"}
	multiRaised := guidance.ToolResultFacts{}.
		WithFeedback(toolrejection.GrepStoppedFilesCode, map[string]any{
			"subject":                        map[string]any{"kind": "file", "id": "primary.go"},
			"grep_input_path":                longInputs[0],
			"grep_stop_line":                 1,
			"grep_stop_resource":             "regex_work_steps",
			"grep_lines_emitted_before_stop": 2,
			"grep_stopped_count":             len(longInputs),
			"grep_stopped_inputs":            longInputs,
			"grep_searched_files":            50,
			"grep_matched_files":             5,
		}, primarySubj).
		WithFeedback(toolrejection.GrepStoppedFilesCode, map[string]any{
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
	if strings.Contains(overflowOut, syntheticSecret) || strings.Contains(fmt.Sprintf("%+v", overflowFacts.Feedback), syntheticSecret) {
		t.Fatalf("overflow EnrichTool leaked raw secret:\nout=%s\nfb=%+v", overflowOut, overflowFacts.Feedback)
	}

	// 3. Screening unavailable: replaces raw entry with fail-closed details AND nil Subject
	// so sensitive subject text cannot be reintroduced from decision.Data.
	fbSvc.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
		DataDir:                dataDir,
		OutputViews:            views,
		CommitAdvisoryEvidence: sqlStore.Evidence.CommitAdvisoryDetail,
		ScreenText:             nil,
	})
	unavailOut, unavailFacts := toolResults.EnrichTool(mkCtx("unavail"), sess, "command", map[string]any{"command": "grep x ."}, "ok\n", smallRaised, nil, 1)
	if len(unavailFacts.Feedback) != 1 {
		t.Fatalf("fail-closed EnrichTool left duplicate raw feedback: %+v", unavailFacts.Feedback)
	}
	if unavailFacts.Feedback[0].Subject != nil {
		t.Fatalf("fail-closed EnrichTool reintroduced Subject from unscreened decision.Data: %+v", unavailFacts.Feedback[0].Subject)
	}
	if unavailFacts.Feedback[0].Details["advisory_detail_unavailable_reason"] != "screening_unavailable" {
		t.Fatalf("expected screening_unavailable, got %+v", unavailFacts.Feedback[0].Details)
	}
	if strings.Contains(unavailOut, syntheticSecret) || strings.Contains(fmt.Sprintf("%+v", unavailFacts.Feedback), syntheticSecret) {
		t.Fatalf("fail-closed EnrichTool leaked raw secret:\nout=%s\nfb=%+v", unavailOut, unavailFacts.Feedback)
	}
}
