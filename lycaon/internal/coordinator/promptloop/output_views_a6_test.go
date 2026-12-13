package promptloop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/scratch"
	storepkg "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func setupOutputViewLoop(t *testing.T, maxSessionBytes int64) (*PromptLoop, *api.Session, string, *outputviews.Manager, *storepkg.Repositories, string) {
	t.Helper()
	dataDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dataDir)
	sqlStore := storepkg.NewSQL(sqlDB)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	dirs, err := scratch.New(dataDir).Ensure(sess.ID)
	testutil.FailErr(t, "ensure session dirs", err)
	var opts []outputviews.Option
	if maxSessionBytes > 0 {
		opts = append(opts, outputviews.WithMaxSessionBytes(maxSessionBytes))
	}
	mgr := outputviews.New(sqlDB, dataDir, opts...)
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{HintConfig: loadCoordinatorTestHintConfig(t)},
		Tools: ToolsDeps{
			DataDir:                   dataDir,
			OutputViews:               mgr,
			ResolveEvidenceHandleFull: sqlStore.Evidence.ResolveEvidenceHandleFull,
		},
	})
	return loop, sess, dirs.Output, mgr, sqlStore, dataDir
}

func TestOutputViewsA6ShortenedJSONTextCappedPagedAndSurfaces(t *testing.T) {
	loop, sess, outputDir, _, sqlStore, dataDir := setupOutputViewLoop(t, 0)

	// 1. Valid whole JSON -> .json view + output_path in structured envelope + shell suggestion on command turn.
	items := make([]map[string]any, 0, 40)
	for i := 0; i < 40; i++ {
		items = append(items, map[string]any{"name": strings.Repeat("item", 20), "index": i})
	}
	rawJSON, err := json.Marshal(map[string]any{"status": "ok", "items": items})
	testutil.FailErr(t, "marshal json", err)
	cmdCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(string) bool { return true }))
	gotJSON := loop.Tools.truncateToolResultForSessionWithMeta(
		cmdCtx, "find",
		toolResultStorageProjection{content: string(rawJSON)}, string(rawJSON),
		512, 64<<10, sess,
		toolOutputFitMeta{toolCallID: "call-json", occurrenceKey: "occ-json", sessionOutputDir: outputDir},
	)
	if !strings.Contains(gotJSON.content, "Code: TOOL_OUTPUT_TRUNCATED") {
		t.Fatalf("expected TOOL_OUTPUT_TRUNCATED, got %q", gotJSON.content)
	}
	_, bodyJSON, _, ok := hostmarker.SplitToolJSONBody(gotJSON.content)
	if !ok {
		t.Fatalf("expected structured JSON body in preview: %q", gotJSON.content)
	}
	var env map[string]any
	testutil.FailErr(t, "unmarshal envelope", json.Unmarshal([]byte(bodyJSON), &env))
	outPath, _ := env["output_path"].(string)
	if !strings.HasPrefix(outPath, "@output/results/") || !strings.HasSuffix(outPath, "/body.json") {
		t.Fatalf("envelope output_path = %q want @output/results/.../body.json", outPath)
	}
	if env["output_representation"] != "json" || env["output_complete"] != true {
		t.Fatalf("unexpected envelope metadata: %#v", env)
	}
	// Shell suggestion uses quoted "$output/...".
	quotedShell := `"` + strings.Replace(outPath, "@output/", "$output/", 1) + `"`
	if !strings.Contains(gotJSON.content, quotedShell) {
		t.Fatalf("expected quoted shell path %s in banner, got %q", quotedShell, gotJSON.content)
	}
	// Digest matches retained screened indented JSON bytes.
	diskPath := filepath.Join(outputDir, filepath.FromSlash(strings.TrimPrefix(outPath, "@output/")))
	fileBytes, err := os.ReadFile(diskPath)
	testutil.FailErr(t, "read json view", err)
	wantIndented := tooloutput.LineAddressableToolJSON(string(rawJSON))
	gotSum := sha256.Sum256(fileBytes)
	wantSum := sha256.Sum256([]byte(wantIndented))
	if hex.EncodeToString(gotSum[:]) != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("json view digest mismatch")
	}
	if !json.Valid(fileBytes) {
		t.Fatalf("body.json is not valid JSON")
	}

	// 2. Python-only turn uses Python environment os.environ["output"].
	pyCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"python"}))
	textPayload := strings.Repeat("alpha-line\n", 120)
	gotPy := loop.Tools.truncateToolResultForSessionWithMeta(
		pyCtx, "command",
		toolResultStorageProjection{content: textPayload}, textPayload,
		256, 64<<10, sess,
		toolOutputFitMeta{toolCallID: "call-py", occurrenceKey: "occ-py", sessionOutputDir: outputDir},
	)
	if !strings.Contains(gotPy.content, `os.environ["output"]`) || !strings.Contains(gotPy.content, "/body.txt") {
		t.Fatalf("expected Python env remedy and .txt path, got %q", gotPy.content)
	}

	// 3. Legitimately capped opaque text -> .txt + incomplete status + retained/original bytes outside file.
	cappedPayload := strings.Repeat("opaque-log-entry\n", 100)
	gotCapped := loop.Tools.truncateToolResultForSessionWithMeta(
		cmdCtx, "command",
		toolResultStorageProjection{content: cappedPayload}, cappedPayload,
		128, 512, sess,
		toolOutputFitMeta{toolCallID: "call-cap", occurrenceKey: "occ-cap", sessionOutputDir: outputDir},
	)
	if !strings.Contains(gotCapped.content, "Code: TOOL_OUTPUT_SPILL_CAPPED") || !strings.Contains(gotCapped.content, "/body.txt") || !strings.Contains(gotCapped.content, "incomplete") {
		t.Fatalf("expected capped text banner with .txt and incomplete status, got %q", gotCapped.content)
	}

	// 4. Already paged response that fits within inline budget produces no view.
	paged := `{"items":[1,2],"page":1,"has_more":true}`
	gotPaged := loop.Tools.truncateToolResultForSessionWithMeta(
		cmdCtx, "find",
		toolResultStorageProjection{content: paged}, paged,
		1024, 64<<10, sess,
		toolOutputFitMeta{toolCallID: "call-paged", occurrenceKey: "occ-paged", sessionOutputDir: outputDir},
	)
	if gotPaged.content != paged || strings.Contains(gotPaged.content, "@output/results/") {
		t.Fatalf("already-paged fitting response should remain untouched: %q", gotPaged.content)
	}

	// 5. No file readers + recall offered: authoritative evidence handle resolution.
	recallOnlyCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"recall"}))

	// 5a. Committed complete evidence record matching retained bytes -> advertises full handle recovery.
	smallRaw := `{"path":"a.go","content":"` + strings.Repeat("x", 1024) + `"}`
	handleFull, _, err := sqlStore.Evidence.CommitEvidenceToolResult(t.Context(), sess.ID, dataDir, "read", map[string]any{"path": "a.go"}, smallRaw)
	testutil.FailErr(t, "commit complete evidence record", err)
	patchedFull := "[" + handleFull + "]\n" + smallRaw
	gotHandleFull := loop.Tools.truncateToolResultForSessionWithMeta(
		recallOnlyCtx, "read",
		toolResultStorageProjection{content: patchedFull}, patchedFull,
		256, 1<<20, sess,
		toolOutputFitMeta{toolCallID: "call-hf", occurrenceKey: "occ-hf", sessionOutputDir: outputDir},
	)
	if !strings.Contains(gotHandleFull.content, `recall(query="handle:`+handleFull+`")`) {
		t.Fatalf("expected full handle recovery for committed complete handle %s, got %q", handleFull, gotHandleFull.content)
	}
	ledger, err := sqlStore.Evidence.LoadLedger(t.Context(), sess.ID)
	testutil.FailErr(t, "load ledger for recall check", err)
	rec, ok := ledger.Handles[handleFull]
	if !ok || rec.Truncated || strings.Join(rec.Body, "\n") != smallRaw {
		t.Fatalf("authoritative evidence ledger did not resolve complete bytes for %s: found=%v truncated=%v", handleFull, ok, rec.Truncated)
	}

	// 5b. Missing handle (never committed) -> must NOT advertise full handle recovery.
	missingTagged := "[read#999]\n" + strings.Repeat("m", 1024)
	gotMissing := loop.Tools.truncateToolResultForSessionWithMeta(
		recallOnlyCtx, "read",
		toolResultStorageProjection{content: missingTagged}, missingTagged,
		128, 1<<20, sess,
		toolOutputFitMeta{toolCallID: "call-hm", occurrenceKey: "occ-hm", sessionOutputDir: outputDir},
	)
	if strings.Contains(gotMissing.content, `recall(query="handle:read#999")`) {
		t.Fatalf("must NOT advertise full handle recovery for missing handle: %q", gotMissing.content)
	}

	// 5c. Mismatched body (tag names real handleFull, but retained payload differs) -> must NOT advertise full recovery.
	mismatchedTagged := "[" + handleFull + "]\n" + strings.Repeat("d", 1024)
	gotMismatch := loop.Tools.truncateToolResultForSessionWithMeta(
		recallOnlyCtx, "read",
		toolResultStorageProjection{content: mismatchedTagged}, mismatchedTagged,
		128, 1<<20, sess,
		toolOutputFitMeta{toolCallID: "call-hmm", occurrenceKey: "occ-hmm", sessionOutputDir: outputDir},
	)
	if strings.Contains(gotMismatch.content, `recall(query="handle:`+handleFull+`")`) {
		t.Fatalf("must NOT advertise full handle recovery when body mismatches: %q", gotMismatch.content)
	}

	// 5d. Unauthorized cross-session handle -> must NOT advertise full recovery.
	otherSess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create other session for handle auth check", err)
	otherDirs, err := scratch.New(dataDir).Ensure(otherSess.ID)
	testutil.FailErr(t, "ensure other session dirs", err)
	gotCross := loop.Tools.truncateToolResultForSessionWithMeta(
		recallOnlyCtx, "read",
		toolResultStorageProjection{content: patchedFull}, patchedFull,
		128, 1<<20, otherSess,
		toolOutputFitMeta{toolCallID: "call-hx", occurrenceKey: "occ-hx", sessionOutputDir: otherDirs.Output},
	)
	if strings.Contains(gotCross.content, `recall(query="handle:`+handleFull+`")`) {
		t.Fatalf("must NOT advertise full handle recovery across sessions: %q", gotCross.content)
	}

	// 5e. Partial / truncated evidence record (>256 KiB cap) -> must NOT advertise full recovery.
	largeRaw := `{"path":"big.go","content":"` + strings.Repeat("y", evidence.EvidenceCaptureBodyCapBytes+4096) + `"}`
	handleBounded, _, err := sqlStore.Evidence.CommitEvidenceToolResult(t.Context(), sess.ID, dataDir, "read", map[string]any{"path": "big.go"}, largeRaw)
	testutil.FailErr(t, "commit bounded evidence record", err)
	patchedBounded := "[" + handleBounded + "]\n" + largeRaw
	gotHandleBounded := loop.Tools.truncateToolResultForSessionWithMeta(
		recallOnlyCtx, "read",
		toolResultStorageProjection{content: patchedBounded}, patchedBounded,
		128, 1<<20, sess,
		toolOutputFitMeta{toolCallID: "call-hb", occurrenceKey: "occ-hb", sessionOutputDir: outputDir},
	)
	if strings.Contains(gotHandleBounded.content, `recall(query="handle:`+handleBounded+`")`) {
		t.Fatalf("must NOT advertise full handle recovery above 256 KiB cap: %q", gotHandleBounded.content)
	}
	if !strings.Contains(gotHandleBounded.content, "bounded historical observation") {
		t.Fatalf("expected truthful bounded observation notice, got %q", gotHandleBounded.content)
	}

	// 5f. Untrusted payload JSON field named "evidence_handle" must never confer handle authority.
	untrustedJSON := `{"evidence_handle":"` + handleFull + `","data":"` + strings.Repeat("u", 1024) + `"}`
	gotUntrusted := loop.Tools.truncateToolResultForSessionWithMeta(
		recallOnlyCtx, "command",
		toolResultStorageProjection{content: untrustedJSON}, untrustedJSON,
		128, 1<<20, sess,
		toolOutputFitMeta{toolCallID: "call-hu", occurrenceKey: "occ-hu", sessionOutputDir: outputDir},
	)
	if strings.Contains(gotUntrusted.content, `recall(query="handle:`+handleFull+`")`) {
		t.Fatalf("untrusted JSON evidence_handle field must not advertise full handle recovery: %q", gotUntrusted.content)
	}
}

func TestOutputViewsA6QuotaFailureHasNoDanglingOutputPath(t *testing.T) {
	loop, sess, outputDir, _, _, _ := setupOutputViewLoop(t, 64)
	cmdCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(string) bool { return true }))
	payload := strings.Repeat("q", 1024)
	got := loop.Tools.truncateToolResultForSessionWithMeta(
		cmdCtx, "command",
		toolResultStorageProjection{content: payload}, payload,
		128, 64<<10, sess,
		toolOutputFitMeta{toolCallID: "call-q", occurrenceKey: "occ-q", sessionOutputDir: outputDir},
	)
	if strings.Contains(got.content, "@output/results/") || strings.Contains(got.content, "$output/results/") {
		t.Fatalf("quota failure must not expose dangling output_path: %q", got.content)
	}
	if !strings.Contains(got.content, "quota_exceeded") {
		t.Fatalf("expected truthful quota_exceeded feedback, got %q", got.content)
	}
}

func TestOutputViewsA6MandatoryRefusalRedactionAndBinaryMetadata(t *testing.T) {
	loop, sess, outputDir, _, _, _ := setupOutputViewLoop(t, 0)
	cmdCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(string) bool { return true }))

	// 1. Mandatory structured spill refusal creates no output view and no dangling path.
	overCapJSON := `{"truncated":true,"data":"` + strings.Repeat("x", 2048) + `"}`
	refused := loop.Tools.truncateToolResultForSessionWithMeta(
		cmdCtx, "find",
		toolResultStorageProjection{content: overCapJSON}, overCapJSON,
		128, 512, sess,
		toolOutputFitMeta{toolCallID: "call-refuse", occurrenceKey: "occ-refuse", sessionOutputDir: outputDir},
	)
	if refused.reject == nil || refused.reject.Code != tooloutput.ToolOutputSpillCapExceededCode {
		t.Fatalf("expected mandatory refusal %s, got %+v", tooloutput.ToolOutputSpillCapExceededCode, refused)
	}
	entries, err := os.ReadDir(filepath.Join(outputDir, scratch.ResultOutputsSubdir))
	if err == nil && len(entries) != 0 {
		t.Fatalf("mandatory refusal created derived view entries: %v", entries)
	}

	// 2. Screening/redaction precedes view materialization: raw secret never enters derived view.
	rawSecret := "pw_test_secret_sentinel_9876543210"
	redactedText := strings.Repeat("line\n", 80) + "token=[REDACTED]\n"
	rawText := strings.Repeat("line\n", 80) + "token=" + rawSecret + "\n"
	gotScreened := loop.Tools.truncateToolResultForSessionWithMeta(
		cmdCtx, "read",
		toolResultStorageProjection{content: redactedText}, rawText,
		128, 64<<10, sess,
		toolOutputFitMeta{toolCallID: "call-redacted", occurrenceKey: "occ-redacted", sessionOutputDir: outputDir},
	)
	if strings.Contains(gotScreened.content, rawSecret) {
		t.Fatalf("raw secret leaked into preview")
	}
	// Verify every materialized file under outputDir/results contains no raw secret.
	testutil.FailErr(t, "walk results dir", filepath.WalkDir(filepath.Join(outputDir, scratch.ResultOutputsSubdir), func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		b, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(b), rawSecret) {
			t.Fatalf("raw secret leaked into derived output view %s", path)
		}
		return nil
	}))

	// 3. Binary artifact metadata: structured JSON accompanying a binary artifact gets
	// a view while preserving its artifact handle fields in the envelope.
	binaryMeta, err := json.Marshal(map[string]any{
		"artifact_id": "art-png-001",
		"mime":        "image/png",
		"bytes":       40960,
		"description": strings.Repeat("captured-viewport-metadata ", 40),
	})
	testutil.FailErr(t, "marshal binary metadata", err)
	gotBinary := loop.Tools.truncateToolResultForSessionWithMeta(
		cmdCtx, "capture_page",
		toolResultStorageProjection{content: string(binaryMeta)}, string(binaryMeta),
		512, 64<<10, sess,
		toolOutputFitMeta{toolCallID: "call-bin", occurrenceKey: "occ-bin", sessionOutputDir: outputDir},
	)
	_, bodyJSON, _, ok := hostmarker.SplitToolJSONBody(gotBinary.content)
	if !ok {
		t.Fatalf("expected structured JSON envelope for binary metadata: %q", gotBinary.content)
	}
	var env map[string]any
	testutil.FailErr(t, "unmarshal binary envelope", json.Unmarshal([]byte(bodyJSON), &env))
	if env["artifact_id"] != "art-png-001" {
		t.Fatalf("binary artifact handle lost from envelope: %#v", env)
	}
	outPath, _ := env["output_path"].(string)
	if !strings.HasPrefix(outPath, "@output/results/") || !strings.HasSuffix(outPath, "/body.json") {
		t.Fatalf("expected json view for structured text accompanying binary artifact, got %q", outPath)
	}
}
