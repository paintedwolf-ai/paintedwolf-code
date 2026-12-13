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
