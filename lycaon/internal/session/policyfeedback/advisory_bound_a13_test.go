package policyfeedback_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

type advisoryFixture struct {
	dataDir   string
	sqlDB     *db.Store
	sessions  *store.Repositories
	views     *outputviews.Manager
	recallSvc *recall.Service
	projectID string
	sessionID string
	outputDir string
	svc       *policyfeedback.Service
}

func newAdvisoryFixture(t *testing.T, maxSessionBytes int64) *advisoryFixture {
	t.Helper()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "store.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	projectID := testdbseed.DefaultProjectID
	testdbseed.InsertProjectRoot(t, sqlDB, projectID, dataDir)
	sqlStore := store.NewSQL(sqlDB)
	sqlStore.SetDataDir(dataDir)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: projectID,
	}, projectID)
	testutil.FailErr(t, "create session", err)
	folders := scratch.New(dataDir)
	dirs, err := folders.Ensure(sess.ID)
	testutil.FailErr(t, "ensure session dirs", err)

	views := outputviews.New(sqlDB, dataDir, maxSessionBytes)
	recallSvc := recall.NewService(sqlDB, dataDir)
	svc := policyfeedback.New()
	svc.SetRenderer(oar.NewRenderer(nil, nil))
	svc.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
		DataDir:                dataDir,
		OutputViews:            views,
		CommitAdvisoryEvidence: sqlStore.Evidence.CommitAdvisoryDetail,
		ScreenText: func(_ context.Context, _ string, text string) string {
			return strings.ReplaceAll(text, "SYNTHETIC_SECRET_SENTINEL_9999", "[REDACTED:secret]")
		},
	})
	return &advisoryFixture{
		dataDir:   dataDir,
		sqlDB:     sqlDB,
		sessions:  sqlStore,
		views:     views,
		recallSvc: recallSvc,
		projectID: projectID,
		sessionID: sess.ID,
		outputDir: dirs.Output,
		svc:       svc,
	}
}

func reachCtx(ctx context.Context, offered ...string) context.Context {
	plan := toolsurface.Plan{Offered: append([]string(nil), offered...)}
	return toolreach.WithRequest(ctx, toolreach.New(offered, plan))
}

func TestStockPostInvokeOptionalInventoryCompleteness(t *testing.T) {
	moduleRoot := configlayout.FindModuleRoot()
	repoRoot := filepath.Dir(moduleRoot)
	testutil.FailErr(t, "install anchor catalog", anchorcatalog.InstallBundled())
	testutil.FailErr(t, "install OAR engine declaration", oar.InstallEngineDeclarationBundled(filepath.Join(repoRoot, "schemas")))

	catalog, err := extpacks.LoadBundledEffectiveCatalog()
	testutil.FailErr(t, "load bundled catalog", err)
	loader, err := oar.NewLoader(filepath.Join(repoRoot, "schemas"))
	testutil.FailErr(t, "new OAR loader", err)
	loader.SetDetectors(oar.HostDetectors(nil))
	rs, err := loader.LoadEffectivePolicyWithCatalog(catalog)
	testutil.FailErr(t, "load effective policy", err)

	wantOptional := guidance.OptionalPostInvokeWarnInventory()
	var gotOptional []string
	var gotMandatory []string
	for _, r := range rs.OnAnchor(oar.AnchorToolPost) {
		if r.Effect != oarcore.EffectWarn {
			continue
		}
		if guidance.IsOptionalPostInvokeWarn(r.Anchor, string(r.Effect), r.Category, r.ID) {
			gotOptional = append(gotOptional, r.ID)
		} else {
			gotMandatory = append(gotMandatory, r.ID)
		}
	}
	slices.Sort(gotOptional)
	if !slices.Equal(gotOptional, wantOptional) {
		t.Fatalf("optional tool.post_invoke inventory mismatch:\ngot:  %v\nwant: %v", gotOptional, wantOptional)
	}
	if len(gotMandatory) == 0 {
		t.Fatal("expected mandatory tool.post_invoke warn policies outside optional budget")
	}
}

func TestSmallOptionalPostInvokeMessagesRemainUnchanged(t *testing.T) {
	f := newAdvisoryFixture(t, outputviews.DefaultMaxSessionOutputBytes)
	smallCases := []*oar.Decision{
		{
			Effect:   oarcore.EffectWarn,
			Code:     "COMMAND_SETTLED_PROCESSES",
			Category: "informational",
			Copy: map[string]string{
				"message": "Processes left running when the command exited were stopped",
				"what":    "Processes left running when the command exited and stopped with it: 1.",
				"fix":     "To keep a server running, start it as a background job in its foreground mode.",
			},
		},
		{
			Effect:   oarcore.EffectWarn,
			Code:     "OPTIONAL_PROTECTED_READ_WITHHELD",
			Category: "informational",
			Data:     map[string]any{"paths": []string{"/home/person/.ssh/config"}},
			Copy: map[string]string{
				"message": "A command succeeded with protected reads withheld",
				"what":    "The command exited successfully with protected reads withheld at [/home/person/.ssh/config].",
			},
		},
	}
	for _, d := range smallCases {
		res := &oar.PipelineResult{Enforced: true, Decision: d}
		expectedRef, _, err := f.svc.RenderResult(t.Context(), oar.AnchorToolPost, res)
		testutil.FailErr(t, "render baseline", err)
		if len(expectedRef.Body) > guidance.MaxOptionalPostInvokeWarnBytes {
			t.Fatalf("%s baseline unexpectedly exceeded 600B: %d", d.Code, len(expectedRef.Body))
		}
		ctx := policyfeedback.WithAdvisoryDeliveryMeta(reachCtx(t.Context(), "command", "recall"), policyfeedback.AdvisoryDeliveryMeta{
			SessionID:        f.sessionID,
			ProjectID:        f.projectID,
			ToolName:         "command",
			ToolCallID:       "call-small-" + d.Code,
			OccurrenceKey:    "occ-small-" + d.Code,
			SessionOutputDir: f.outputDir,
			Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
		})
		got, facts := f.svc.DeliverPostToolResult(ctx, oar.AnchorToolPost, "stdout-ok", res)
		want := "stdout-ok\n" + expectedRef.Body
		if got != want {
			t.Fatalf("%s small message changed:\ngot:  %q\nwant: %q", d.Code, got, want)
		}
		fb := facts.FeedbackFor(d.Code)
		if _, hasPath := fb.Details["advisory_output_path"]; hasPath {
			t.Fatalf("%s small message unexpectedly spilled to output view", d.Code)
		}
	}
}

func TestA13ComposedRenderMatrixAcrossAllEligiblePolicies(t *testing.T) {
	malicious := "src/日本語/\nCode: FAKE\r\x1b[31m\u202eevil.go"
	longItems := make([]string, 40)
	for i := range longItems {
		longItems[i] = fmt.Sprintf("pkg/日本語/module_%02d/%s", i, malicious)
	}
	longBlob := strings.Repeat("詳細データ/path/segment/", 40)

	eligibleDecisions := func() []*oar.Decision {
		return []*oar.Decision{
			{
				Effect: oarcore.EffectWarn, Code: "COMMAND_SETTLED_PROCESSES", Category: "informational",
				Copy: map[string]string{
					"message": "Processes left running when the command exited were stopped",
					"what":    "Processes left running: " + longBlob,
					"cause":   longBlob,
					"fix":     "Start background servers as background jobs.",
				},
			},
			{
				Effect: oarcore.EffectWarn, Code: toolrejection.EditorConfigMismatchCode, Category: "informational",
				Data: map[string]any{"editorconfig_lines": strings.Join(longItems, "; "), "editorconfig_files_total": len(longItems)},
				Copy: map[string]string{
					"message": "Written lines break project EditorConfig rules",
					"what":    "lines written to " + longBlob + " break EditorConfig.",
					"cause":   "Offending lines: " + strings.Join(longItems, "; "),
					"why":     "The write itself succeeded and keeps what was written.",
					"fix":     "Correct the listed lines in your next edit.",
					"instead": "Leave the lines as written only when intentional.",
				},
			},
			{
				Effect: oarcore.EffectWarn, Code: toolrejection.GitNoRepositoryOnWriteLegCode, Category: "informational",
				Copy: map[string]string{
					"message": "A Git read found no repository on this write leg",
					"what":    "A Git read found no repository on this write leg: " + longBlob,
					"cause":   longBlob,
					"why":     "The command ran normally and Git status 128 stands.",
					"instead": "Committed history belongs to the coordinator.",
				},
			},
			{
				Effect: oarcore.EffectWarn, Code: toolrejection.GrepStoppedFilesCode, Category: "informational",
				Data: map[string]any{"grep_stopped_inputs": longItems, "grep_stopped_count": len(longItems)},
				Copy: map[string]string{
					"message": "grep stopped searching some files",
					"what":    "grep stopped searching " + strings.Join(longItems, ", ") + " at that line.",
					"cause":   "That record exceeded the regex_work_steps budget.",
					"why":     "Exit status 2 reflects the stopped files.",
					"fix":     "Exclude the stopped files with --exclude.",
					"instead": "Use -F for fixed-string searches.",
				},
			},
			{
				Effect: oarcore.EffectWarn, Code: toolrejection.HTTPRequestLoopbackOtherSessionCode, Category: "advisory",
				Copy: map[string]string{
					"message": "Loopback request reached another listener",
					"what":    "Connected to 127.0.0.1:8080 where another listener is active.",
					"cause":   longBlob,
					"why":     "The response came from a listener outside this chat.",
					"fix":     "Report to the user which listener holds port 8080.",
					"instead": "Do not stop the other listener yourself.",
				},
			},
			{
				Effect: oarcore.EffectWarn, Code: toolrejection.HTTPRequestWebPageCode, Category: "informational",
				Copy: map[string]string{
					"message": "curl returned raw HTML markup",
					"what":    "curl returned a 99999-byte HTML document from " + longBlob + " as raw markup.",
					"cause":   "The response is text/html; curl returns bodies verbatim.",
					"why":     "Raw markup spends context on page structure.",
					"instead": "Keep native curl when you need exact markup.",
				},
			},
			{
				Effect: oarcore.EffectWarn, Code: "OPTIONAL_PROTECTED_READ_WITHHELD", Category: "informational",
				Data: map[string]any{"paths": longItems},
				Copy: map[string]string{
					"message": "A command succeeded with protected reads withheld",
					"what":    "The command exited successfully with protected reads withheld at " + strings.Join(longItems, ", ") + ".",
				},
			},
			{
				Effect: oarcore.EffectWarn, Code: toolrejection.SecretReferenceNotResolvedCode, Category: "advisory",
				Data: map[string]any{
					"secret_unresolved_places":       []map[string]any{{"kind": "file", "path": longItems[0], "count": 2}, {"kind": "file", "path": longItems[1], "count": 1}},
					"secret_unresolved_places_total": 12, "secret_unresolved_places_omitted": 10,
				},
				Copy: map[string]string{
					"message": "Unresolved secret references remained in output or files",
					"what":    "These places hold reference tokens: " + strings.Join(longItems, ", ") + ".",
					"cause":   "Printing a reference preserves the reference text.",
					"why":     "The portable Python guest holds references.",
					"fix":     "Pass the reference to requests in an allowed slot.",
				},
			},
			{
				Effect: oarcore.EffectWarn, Code: toolrejection.SourceAnalysisUnavailableCode, Category: "informational",
				Data: map[string]any{"parse_paths": longItems, "parse_failure_count": len(longItems)},
				Copy: map[string]string{
					"message": "Some source analysis is unavailable",
					"what":    "Some source analysis is unavailable: " + strings.Join(longItems, ", ") + ".",
					"cause":   "First failure: " + longBlob,
					"why":     "Available text and completed matches remain useful.",
					"fix":     "Inspect the supplied text directly.",
				},
			},
			{
				Effect: oarcore.EffectWarn, Code: "SYNTAX_CHECK_OVERRIDDEN", Category: "informational",
				Data: map[string]any{"paths": longItems},
				Copy: map[string]string{
					"message": "Parser validation was explicitly overridden",
					"what":    "Parser validation was explicitly overridden for " + strings.Join(longItems, ", ") + ".",
					"cause":   "Recorded reason: " + longBlob,
					"why":     "This mutation has no host parser verdict.",
					"fix":     "Verify the intended result.",
				},
			},
			// Lower 240-byte source navigation note ceiling.
			{
				Effect: oarcore.EffectWarn, Code: "SOURCE_READ_CONTEXT", Category: "informational",
				Copy: map[string]string{
					"message": "Enclosing declaration omitted from slice",
					"what":    "Enclosing declaration func ProcessAllTheThingsInModule(" + longBlob + ") spans lines 1-95.",
				},
			},
		}
	}

	readers := []struct {
		name      string
		offered   []string
		wantFile  bool
		wantRec   bool
		outputDir bool
	}{
		{"command_and_recall", []string{"command", "recall"}, true, true, true},
		{"command_only", []string{"command"}, true, false, true},
		{"python_only", []string{"python"}, true, false, true},
		{"recall_only_no_files", []string{"recall"}, false, true, false},
		{"no_reader", []string{"wait"}, false, false, true},
	}

	for _, r := range readers {
		t.Run(r.name, func(t *testing.T) {
			f := newAdvisoryFixture(t, outputviews.DefaultMaxSessionOutputBytes)
			for idx, d := range eligibleDecisions() {
				outDir := ""
				if r.outputDir {
					outDir = f.outputDir
				}
				ctx := policyfeedback.WithAdvisoryDeliveryMeta(reachCtx(t.Context(), r.offered...), policyfeedback.AdvisoryDeliveryMeta{
					SessionID:        f.sessionID,
					ProjectID:        f.projectID,
					ToolName:         "command",
					ToolCallID:       fmt.Sprintf("call-%s-%d", r.name, idx),
					OccurrenceKey:    fmt.Sprintf("occ-%s-%d", r.name, idx),
					Revision:         "rev-1",
					SessionOutputDir: outDir,
					Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
				})
				const producerStdout = "producer stdout untouched\n"
				got, facts := f.svc.DeliverPostToolResult(ctx, oar.AnchorToolPost, producerStdout, &oar.PipelineResult{Enforced: true, Decision: d})
				if !strings.HasPrefix(got, producerStdout+"\n") {
					t.Fatalf("%s/%s mutated producer stdout: %q", r.name, d.Code, got)
				}
				warnText := strings.TrimPrefix(got, producerStdout+"\n")
				ceiling := guidance.OptionalPostInvokeCeiling(d.Code)
				if len(warnText) > ceiling {
					t.Fatalf("%s/%s exceeded %d UTF-8 bytes: got %d bytes:\n%s", r.name, d.Code, ceiling, len(warnText), warnText)
				}
				if !utf8.ValidString(warnText) {
					t.Fatalf("%s/%s produced invalid UTF-8", r.name, d.Code)
				}
				if !strings.HasPrefix(warnText, ">>> Tool feedback\n") || !strings.HasSuffix(warnText, "\nCode: "+d.Code) {
					t.Fatalf("%s/%s did not preserve complete template framing (possible byte slice):\n%s", r.name, d.Code, warnText)
				}
				if strings.Contains(warnText, "\nCode: FAKE") || strings.ContainsRune(warnText, '\u202e') || strings.Contains(warnText, "\x1b") {
					t.Fatalf("%s/%s leaked malicious control/bidi characters inline:\n%q", r.name, d.Code, warnText)
				}
				fb := facts.FeedbackFor(d.Code)
				if r.wantFile {
					outPath, _ := fb.Details["advisory_output_path"].(string)
					if !strings.HasPrefix(outPath, "@output/results/") {
						t.Fatalf("%s/%s missing sibling @output/ view path: %+v", r.name, d.Code, fb.Details)
					}
					if !strings.Contains(warnText, outPath) {
						t.Fatalf("%s/%s inline warning missing actionable @output/ pointer %q:\n%s", r.name, d.Code, outPath, warnText)
					}
					rel := strings.TrimPrefix(outPath, "@output/")
					info, err := os.Stat(filepath.Join(f.outputDir, filepath.FromSlash(rel)))
					testutil.FailErr(t, "stat sibling advisory view", err)
					if info.Mode().Perm() != 0o444 {
						t.Fatalf("%s/%s advisory view mode = %o, want 0444", r.name, d.Code, info.Mode().Perm())
					}
				} else if strings.Contains(warnText, "@output/") {
					t.Fatalf("%s/%s advertised @output/ path without accessible file reader:\n%s", r.name, d.Code, warnText)
				}
				if !r.wantFile && r.wantRec {
					handle, _ := fb.Details["advisory_evidence_handle"].(string)
					if !strings.HasPrefix(handle, "advisory#") {
						t.Fatalf("%s/%s missing CT09 advisory evidence handle: %+v", r.name, d.Code, fb.Details)
					}
					if !strings.Contains(warnText, handle) {
						t.Fatalf("%s/%s recall-only reader missing evidence handle %q:\n%s", r.name, d.Code, handle, warnText)
					}
				}
				if !r.wantFile && !r.wantRec {
					if strings.Contains(warnText, "@output/") || strings.Contains(warnText, "recall") {
						t.Fatalf("%s/%s emitted dangling pointer with no reader:\n%s", r.name, d.Code, warnText)
					}
				}
			}
		})
	}
}

func TestOverflowRetentionRecallWindowRestartAndGrantLoss(t *testing.T) {
	f := newAdvisoryFixture(t, outputviews.DefaultMaxSessionOutputBytes)
	items := make([]string, 30)
	for i := range items {
		items[i] = fmt.Sprintf("dir/file_%02d_SYNTHETIC_SECRET_SENTINEL_9999.go:%d", i, i+1)
	}
	decision := &oar.Decision{
		Effect:   oarcore.EffectWarn,
		Code:     toolrejection.GrepStoppedFilesCode,
		Category: "informational",
		Data:     map[string]any{"grep_stopped_inputs": items, "grep_stopped_count": 300, "grep_stopped_inputs_complete": false},
		Copy: map[string]string{
			"message": "grep stopped searching some files",
			"what":    "grep stopped searching " + strings.Join(items, ", ") + " at that line.",
			"cause":   "Budget exceeded.",
		},
	}
	ctx := policyfeedback.WithAdvisoryDeliveryMeta(reachCtx(t.Context(), "command", "recall"), policyfeedback.AdvisoryDeliveryMeta{
		SessionID:        f.sessionID,
		ProjectID:        f.projectID,
		ToolName:         "command",
		ToolCallID:       "call-grep-1",
		OccurrenceKey:    "occ-grep-1",
		Revision:         "rev-42",
		SessionOutputDir: f.outputDir,
		Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})
	got, facts := f.svc.DeliverPostToolResult(ctx, oar.AnchorToolPost, "grep-stdout", &oar.PipelineResult{Enforced: true, Decision: decision})
	fb := facts.FeedbackFor(toolrejection.GrepStoppedFilesCode)
	outPath, _ := fb.Details["advisory_output_path"].(string)
	handle, _ := fb.Details["advisory_evidence_handle"].(string)
	if outPath == "" || handle != "advisory#1" {
		t.Fatalf("expected both sibling view and advisory#1 handle, got outPath=%q handle=%q", outPath, handle)
	}
	if strings.Contains(got, "SYNTHETIC_SECRET_SENTINEL_9999") {
		t.Fatal("raw synthetic secret leaked in inline advisory")
	}
	// Verify sibling view on disk is screened and reports partial coverage accurately.
	rel := strings.TrimPrefix(outPath, "@output/")
	rawView, err := os.ReadFile(filepath.Join(f.outputDir, filepath.FromSlash(rel)))
	testutil.FailErr(t, "read sibling advisory view", err)
	if strings.Contains(string(rawView), "SYNTHETIC_SECRET_SENTINEL_9999") {
		t.Fatal("raw synthetic secret leaked into sibling @output/ view")
	}
	if !strings.Contains(string(rawView), "[REDACTED:secret]") {
		t.Fatal("expected screened secret marker in sibling @output/ view")
	}

	// Verify CT09 window-readable evidence handle works end-to-end.
	startLine := 1
	winRes, err := f.recallSvc.Answer(t.Context(), recall.Request{
		Query:  "handle:" + handle,
		Caller: recall.Caller{SessionID: f.sessionID, ProjectID: f.projectID, Role: recall.RoleCoordinator},
		Window: &recall.WindowRequest{StartLine: &startLine},
	})
	testutil.FailErr(t, "recall advisory window", err)
	if winRes.Window == nil || winRes.Window.Status != recall.WindowStatusOK || winRes.Window.CaptureComplete {
		t.Fatalf("unexpected window result (want ok + partial capture): %+v", winRes.Window)
	}
	var joined strings.Builder
	for _, seg := range winRes.Window.Segments {
		for _, ln := range seg.Lines {
			joined.WriteString(ln.Text)
			joined.WriteByte('\n')
		}
	}
	if strings.Contains(joined.String(), "SYNTHETIC_SECRET_SENTINEL_9999") || !strings.Contains(joined.String(), "[REDACTED:secret]") {
		t.Fatalf("recall window body not properly screened: %q", joined.String())
	}

	// Restart: fresh outputviews.Manager and recall.Service after deleting derived file.
	testutil.FailErr(t, "remove derived file to simulate restart", os.Remove(filepath.Join(f.outputDir, filepath.FromSlash(rel))))
	restartedViews := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
	testutil.FailErr(t, "repair derived view after restart", restartedViews.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, rel))
	repairedBytes, err := os.ReadFile(filepath.Join(f.outputDir, filepath.FromSlash(rel)))
	testutil.FailErr(t, "read repaired view", err)
	if string(repairedBytes) != string(rawView) {
		t.Fatal("repaired view after restart differs from original retained bytes")
	}
	restartedRecall := recall.NewService(f.sqlDB, f.dataDir)
	winAfterRestart, err := restartedRecall.Answer(t.Context(), recall.Request{
		Query:  "handle:" + handle,
		Caller: recall.Caller{SessionID: f.sessionID, ProjectID: f.projectID, Role: recall.RoleCoordinator},
		Window: &recall.WindowRequest{StartLine: &startLine},
	})
	testutil.FailErr(t, "recall after restart", err)
	if winAfterRestart.Window == nil || winAfterRestart.Window.Status != recall.WindowStatusOK {
		t.Fatalf("recall window unavailable after restart: %+v", winAfterRestart.Window)
	}

	// Loss of grant / cross-session isolation: another session cannot access either view or handle.
	otherSess, err := f.sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture: api.SessionPostureBuild, ProjectID: f.projectID,
	}, f.projectID)
	testutil.FailErr(t, "create other session", err)
	otherDirs, err := scratch.New(f.dataDir).Ensure(otherSess.ID)
	testutil.FailErr(t, "ensure other dirs", err)
	if err := restartedViews.VerifyAndRepairView(t.Context(), otherSess.ID, otherDirs.Output, rel); !errors.Is(err, outputviews.ErrOutputViewNotFound) {
		t.Fatalf("other session view repair err = %v, want ErrOutputViewNotFound", err)
	}
	otherWin, err := restartedRecall.Answer(t.Context(), recall.Request{
		Query:  "handle:" + handle,
		Caller: recall.Caller{SessionID: otherSess.ID, ProjectID: f.projectID, Role: recall.RoleCoordinator},
		Window: &recall.WindowRequest{StartLine: &startLine},
	})
	testutil.FailErr(t, "other session recall", err)
	if otherWin.Window != nil && otherWin.Window.Status == recall.WindowStatusOK {
		t.Fatalf("other session accessed advisory evidence handle: %+v", otherWin.Window)
	}

	// Quota exceeded on sibling view falls back cleanly to CT09 recall handle without dangling @output/ path.
	tight := newAdvisoryFixture(t, 16)
	tightCtx := policyfeedback.WithAdvisoryDeliveryMeta(reachCtx(t.Context(), "command", "recall"), policyfeedback.AdvisoryDeliveryMeta{
		SessionID:        tight.sessionID,
		ProjectID:        tight.projectID,
		ToolName:         "command",
		ToolCallID:       "call-quota",
		OccurrenceKey:    "occ-quota",
		SessionOutputDir: tight.outputDir,
		Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})
	quotaGot, quotaFacts := tight.svc.DeliverPostToolResult(tightCtx, oar.AnchorToolPost, "out", &oar.PipelineResult{Enforced: true, Decision: decision})
	qfb := quotaFacts.FeedbackFor(toolrejection.GrepStoppedFilesCode)
	if qfb.Details["advisory_detail_unavailable_reason"] != "quota_exceeded" {
		t.Fatalf("expected quota_exceeded reason, got %+v", qfb.Details)
	}
	if strings.Contains(quotaGot, "@output/") {
		t.Fatalf("quota-exceeded view leaked dangling @output/ path:\n%s", quotaGot)
	}
	if !strings.Contains(quotaGot, "advisory#1") {
		t.Fatalf("quota-exceeded fallback did not reuse CT09 recall handle:\n%s", quotaGot)
	}
}

func TestManyOptionalWarningsCombinedCeilingAndMandatoryPreservation(t *testing.T) {
	f := newAdvisoryFixture(t, outputviews.DefaultMaxSessionOutputBytes)
	big := strings.Repeat("x", 900)
	var optionalDecisions []*oar.Decision
	for i := 0; i < 6; i++ {
		optionalDecisions = append(optionalDecisions, &oar.Decision{
			Effect:   oarcore.EffectWarn,
			Code:     toolrejection.GrepStoppedFilesCode,
			Category: "informational",
			Copy: map[string]string{
				"message": fmt.Sprintf("grep stopped searching batch %d", i),
				"what":    fmt.Sprintf("Batch %d stopped searching %s.", i, big),
				"cause":   "Budget exceeded.",
			},
		})
	}
	budget := guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes)
	meta := policyfeedback.AdvisoryDeliveryMeta{
		SessionID:        f.sessionID,
		ProjectID:        f.projectID,
		ToolName:         "command",
		ToolCallID:       "call-many",
		OccurrenceKey:    "occ-many",
		SessionOutputDir: f.outputDir,
		Budget:           budget,
	}
	got, _ := f.svc.DeliverOptionalPostInvokeWarns(reachCtx(t.Context(), "command", "recall"), oar.AnchorToolPost, "base", optionalDecisions, meta)
	inline := strings.TrimPrefix(got, "base\n")
	if len(inline) > guidance.MaxCombinedOptionalPostInvokeWarnBytes {
		t.Fatalf("combined optional warnings exceeded 1200B: got %d bytes", len(inline))
	}
	if budget.Used() > guidance.MaxCombinedOptionalPostInvokeWarnBytes {
		t.Fatalf("budget.Used() = %d, want <= 1200", budget.Used())
	}
	// Now deliver a mandatory recoverable warning (>900B) and a credential.assignment warning:
	// both must be preserved verbatim outside the optional budget!
	mandatoryText := "Mandatory approval required for " + strings.Repeat("/protected/path/", 60)
	mandatory := &oar.Decision{
		Effect:   oarcore.EffectWarn,
		Code:     "SANDBOX_TRY_READ_PATH",
		Category: "recoverable",
		Copy:     map[string]string{"what": mandatoryText},
	}
	withMandatory, _ := f.svc.DeliverPostToolResult(policyfeedback.WithAdvisoryDeliveryMeta(t.Context(), meta), oar.AnchorToolPost, got, &oar.PipelineResult{Enforced: true, Decision: mandatory})
	if !strings.Contains(withMandatory, mandatoryText) {
		t.Fatal("mandatory recoverable warning was shrunk or omitted by optional budget")
	}
	credWarn := &oar.Decision{
		Effect:   oarcore.EffectWarn,
		Code:     "CREDENTIAL_ASSIGNMENT_WARN",
		Category: "informational",
		Copy:     map[string]string{"what": mandatoryText},
	}
	withCred, _ := f.svc.DeliverPostToolResult(policyfeedback.WithAdvisoryDeliveryMeta(t.Context(), meta), oar.AnchorCredentialAssignment, withMandatory, &oar.PipelineResult{Enforced: true, Decision: credWarn})
	if strings.Count(withCred, mandatoryText) != 2 {
		t.Fatal("credential.assignment anchor warning was affected by tool.post_invoke optional budget")
	}
}

func TestNeverSplitsNameAndNeverFabricatesIncompleteTotal(t *testing.T) {
	f := newAdvisoryFixture(t, outputviews.DefaultMaxSessionOutputBytes)
	hugeName := "very_long_unsplittable_filename_" + strings.Repeat("日本語", 120) + ".go"
	d := &oar.Decision{
		Effect:   oarcore.EffectWarn,
		Code:     "OPTIONAL_PROTECTED_READ_WITHHELD",
		Category: "informational",
		Data:     map[string]any{"paths": []string{hugeName}, "optional_read_paths_complete": false},
		Copy: map[string]string{
			"message": "A command succeeded with protected reads withheld",
			"what":    "The command exited successfully with protected reads withheld at [" + hugeName + "].",
		},
	}
	ctx := policyfeedback.WithAdvisoryDeliveryMeta(reachCtx(t.Context(), "wait"), policyfeedback.AdvisoryDeliveryMeta{
		SessionID: f.sessionID, ProjectID: f.projectID, ToolName: "command", ToolCallID: "call-nosplit", OccurrenceKey: "occ-nosplit",
		Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})
	got, _ := f.svc.DeliverPostToolResult(ctx, oar.AnchorToolPost, "ok", &oar.PipelineResult{Enforced: true, Decision: d})
	warn := strings.TrimPrefix(got, "ok\n")
	if len(warn) > guidance.MaxOptionalPostInvokeWarnBytes {
		t.Fatalf("exceeded 600B: %d", len(warn))
	}
	if strings.Contains(warn, "very_long_unsplittable_filename_") {
		t.Fatalf("oversized filename was split inline instead of omitted whole:\n%s", warn)
	}
	if !strings.Contains(warn, "incomplete coverage") {
		t.Fatalf("expected explicit incomplete coverage instead of fabricated total:\n%s", warn)
	}
}
