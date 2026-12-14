package promptloop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratch"
	storepkg "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOutputDeliveryRefusalRetainsExecutionAndEvaluatesOnce(t *testing.T) {
	root := testutil.CheckoutRoot(t)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallFile(filepath.Join(root, "lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml")))
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "create loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Tools: ToolsDeps{
			BlockPlane: &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(nil, nil)},
		},
	})
	for _, code := range []string{tooloutput.ToolResultTooLargeCode, tooloutput.ToolOutputSpillCapExceededCode, tooloutput.ToolOutputSpillUnavailableCode} {
		rule, _ := rules.Get(code)
		rule.OnFire = []oar.OnFireAction{oar.OnFireIncrementCounter}
		for _, outcome := range []api.ToolResultOutcome{api.ToolResultOutcomeCompleted, api.ToolResultOutcomeError} {
			t.Run(code+"/"+string(outcome), func(t *testing.T) {
				sess := &api.Session{ID: t.Name()}
				run := toolInvocation{invoked: true, facts: (guidance.ToolResultFacts{Outcome: outcome}).WithCode("PRIOR_ADVISORY"), captures: toolCaptures{ownerRef: "existing-operation"}}
				if outcome == api.ToolResultOutcomeError {
					run.failure = &api.InvocationFailure{Code: "ORIGINAL_FAILURE", Class: api.FailureClassOwnerError}
				}
				data := map[string]any{"bytes": 2048, "cap": 1024}
				got := loop.Tools.refuseOutputDelivery(t.Context(), sess, api.ToolCall{Name: "command"}, tools.ToolContext{Identity: tools.InvocationIdentity{Agent: "coordinator"}}, run, code, data)
				details := got.facts.FeedbackFor(code).Details
				if got.facts.PrimaryCode() != code || !got.facts.HasCode("PRIOR_ADVISORY") {
					t.Fatalf("settled refusal identity or prior advisory lost: %+v", got.facts)
				}
				if !got.invoked || got.captures.ownerRef != run.captures.ownerRef || details["execution_outcome"] != string(outcome) {
					t.Fatalf("execution state lost: %+v", got)
				}
				if got.reject == nil || !carriesRuleCopy(got.reject.Copy) || !strings.Contains(got.reject.Copy["cause"], string(outcome)) {
					t.Fatalf("evaluated copy lost execution outcome: %+v", got.reject)
				}
				if got.failure.CallerFault() || got.failure.Retryable {
					t.Fatalf("output failure became a caller retry: %+v", got.failure)
				}
				if outcome == api.ToolResultOutcomeError && details["execution_failure_code"] != "ORIGINAL_FAILURE" {
					t.Fatalf("original failure lost: %+v", details)
				}
				if _, changed := data["execution_outcome"]; changed {
					t.Fatal("observation mutated the caller's data")
				}
				if count := pipeline.Counters().Get(sess.ID, rule.Qualified(), oar.CounterFire); count != 1 {
					t.Fatalf("output refusal evaluated %d times", count)
				}
			})
		}
	}
}

func TestOutputSpillRefusalReturnsObservationWithoutClaimingASpill(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Tools: ToolsDeps{
			DataDir: t.TempDir(),
		},
	})
	content := `{"truncated":true,"value":"` + strings.Repeat("x", 2048) + `"}`
	got := loop.Tools.truncateToolResultForSessionWithMeta(t.Context(), "command", toolResultStorageProjection{content: content}, content, 128, 1024, &api.Session{ID: "session", ProjectID: "project"}, toolOutputFitMeta{})
	if got.reject == nil || got.reject.Code != tooloutput.ToolOutputSpillCapExceededCode {
		t.Fatalf("spill observation = %+v", got)
	}
	if got.content != "" || got.limit.Spilled || got.facts.PrimaryCode() != "" {
		t.Fatalf("unadmitted spill claimed delivery before occurrence evaluation: %+v", got)
	}
}

func setupOutputViewLoop(t *testing.T, maxSessionBytes int64) (*PromptLoop, *api.Session, string, *outputviews.Manager, *storepkg.Repositories, db.Handle, string) {
	t.Helper()
	dataDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dataDir)
	sqlStore := storepkg.NewSQL(sqlDB)
	sqlStore.SetDataDir(dataDir)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	dirs, err := scratch.New(dataDir).Ensure(sess.ID)
	testutil.FailErr(t, "ensure session dirs", err)
	mgr := outputviews.New(sqlDB, dataDir, maxSessionBytes)
	deps := StoreDeps(sqlStore)
	deps.Closeout.HintConfig = loadCoordinatorTestHintConfig(t)
	deps.Tools.DataDir = dataDir
	deps.Tools.OutputViews = mgr
	deps.Tools.ResolveEvidenceHandleFull = sqlStore.Evidence.ResolveEvidenceHandleFull
	deps.Tools.CommitEvidenceToolResult = func(ctx context.Context, sessionID string, _ *api.Session, toolName string, args map[string]any, content, _ string) (string, string, error) {
		return sqlStore.Evidence.CommitEvidenceToolResult(ctx, sessionID, dataDir, toolName, args, content)
	}
	loop := NewPromptLoopForTest(deps)
	return loop, sess, dirs.Output, mgr, sqlStore, sqlDB, dataDir
}

func TestOutputViewsA6ShortenedJSONTextCappedPagedAndSurfaces(t *testing.T) {
	loop, sess, outputDir, _, _, _, _ := setupOutputViewLoop(t, 0)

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
}

func TestOutputViewsA6FreshBatchCommitAndRealRecall(t *testing.T) {
	loop, sess, outputDir, _, _, sqlDB, dataDir := setupOutputViewLoop(t, 0)

	// No file readers + recall offered: fresh raw results flow through real
	// sequential and parallel batch commit, minting evidence ONCE and binding the
	// spill hint only after authoritative evidence exists, verified with real
	// recall.Service.Answer queries.
	recallOnlyCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"recall"}))
	recallSvc := recall.NewService(sqlDB, dataDir)
	caller := recall.Caller{SessionID: sess.ID, ProjectID: sess.ProjectID}

	// 5a. Fresh raw result through sequential persistClassifiedToolOutcome + real recall query.
	smallRaw := "fresh-write-body-" + strings.Repeat("x", 1024)
	projSeq := loop.Tools.truncateToolResultForSessionWithMeta(
		recallOnlyCtx, "write",
		toolResultStorageProjection{content: smallRaw}, smallRaw,
		256, 1<<20, sess,
		toolOutputFitMeta{toolCallID: "call-seq-1", occurrenceKey: "occ-seq-1", sessionOutputDir: outputDir},
	)
	if strings.Contains(projSeq.content, `recall(query="handle:`) {
		t.Fatalf("pre-commit projection must not advertise an unminted handle: %q", projSeq.content)
	}
	seqRun := toolInvocation{content: projSeq.content, facts: projSeq.facts}
	seqMsg := loop.Tools.composeToolResultMessage(recallOnlyCtx, sess, sess.ID, api.ToolCall{ID: "call-seq-1", Name: "write", Args: map[string]any{"path": "a.go"}}, "asst-1", api.MessageOriginTool, &seqRun)
	lastTS := time.Now().UTC()
	st := &promptLoopTurnState{}
	history, err := loop.Batch.persistClassifiedToolOutcome(recallOnlyCtx, sess.ID, sess, nil, toolCallOutcome{
		toolName:       "write",
		toolArgs:       map[string]any{"path": "a.go"},
		toolMsg:        seqMsg,
		handleEligible: true,
		spill:          projSeq.spill,
	}, &lastTS, st)
	testutil.FailErr(t, "persist sequential spilled outcome", err)
	if len(history) != 1 || len(history[0].EvidenceHandles) != 1 {
		t.Fatalf("expected 1 persisted message with 1 minted handle, got %+v", history)
	}
	handleFull := history[0].EvidenceHandles[0]
	if !strings.Contains(history[0].Content, `recall(query="handle:`+handleFull+`")`) {
		t.Fatalf("expected full handle recovery for committed handle %s, got %q", handleFull, history[0].Content)
	}
	// Verify real recall query returns the complete screened retained bytes without truncation.
	recalledSeq, err := recallSvc.Answer(t.Context(), recall.Request{Query: "handle:" + handleFull, Caller: caller})
	testutil.FailErr(t, "recall complete sequential handle", err)
	if recalledSeq.Resolution != recall.ResolutionMatched || len(recalledSeq.Hits) != 1 || recalledSeq.Hits[0].BodyTruncated {
		t.Fatalf("recall did not resolve complete body for %s: %+v", handleFull, recalledSeq)
	}
	if got := strings.Join(recalledSeq.Hits[0].Body, "\n"); got != smallRaw {
		t.Fatalf("recall body mismatch for %s: len=%d want %d", handleFull, len(got), len(smallRaw))
	}

	// 5b. Parallel batch commit: one result within recall.BodyMaxLines + cap
	// (full recall advertised & verified), one >recall.BodyMaxLines (90 lines ->
	// recall truncates so must NOT advertise full recovery), and one >256 KiB cap
	// (evidence truncated so must NOT advertise full recovery).
	parSmall := "parallel-write-body-" + strings.Repeat("p", 1024)
	manyRanges := make([]map[string]any, 0, recall.BodyMaxLines+10)
	for i := 1; i <= recall.BodyMaxLines+10; i++ {
		manyRanges = append(manyRanges, map[string]any{
			"offset":   i,
			"end_line": i,
			"content":  fmt.Sprintf("line-%03d-%s", i, strings.Repeat("l", 16)),
		})
	}
	parManyLinesJSON, err := json.Marshal(map[string]any{"path": "long.txt", "ranges": manyRanges})
	testutil.FailErr(t, "marshal many-lines read", err)
	parTooLarge := `{"path":"big.go","content":"` + strings.Repeat("y", evidence.EvidenceCaptureBodyCapBytes+4096) + `"}`

	parCalls := []api.ToolCall{
		{ID: "call-par-1", Name: "write", Args: map[string]any{"path": "p1.go"}},
		{ID: "call-par-2", Name: "read", Args: map[string]any{"path": "long.txt"}},
		{ID: "call-par-3", Name: "read", Args: map[string]any{"path": "big.go"}},
	}
	parRaws := []string{parSmall, string(parManyLinesJSON), parTooLarge}
	parCommit := newParallelBatchCommit(history, parCalls, &lastTS, nil, 0, st, sess, sess.ID)
	parOutcomes := make([]toolCallOutcome, len(parCalls))
	for i, c := range parCalls {
		proj := loop.Tools.truncateToolResultForSessionWithMeta(
			recallOnlyCtx, c.Name,
			toolResultStorageProjection{content: parRaws[i]}, parRaws[i],
			256, 1<<20, sess,
			toolOutputFitMeta{toolCallID: c.ID, occurrenceKey: "occ-" + c.ID, sessionOutputDir: outputDir},
		)
		run := toolInvocation{content: proj.content, facts: proj.facts}
		msg := loop.Tools.composeToolResultMessage(recallOnlyCtx, sess, sess.ID, c, "asst-2", api.MessageOriginTool, &run)
		parOutcomes[i] = toolCallOutcome{
			index:          i,
			toolName:       c.Name,
			toolArgs:       c.Args,
			toolMsg:        msg,
			handleEligible: true,
			spill:          proj.spill,
		}
		loop.Batch.appendParallelResult(recallOnlyCtx, parCommit, &parOutcomes[i])
		testutil.FailErr(t, "appendParallelResult "+c.ID, parOutcomes[i].err)
	}
	testutil.FailErr(t, "finishParallelToolOutcomes", loop.Batch.finishParallelToolOutcomes(recallOnlyCtx, parCommit, parOutcomes))

	// Parallel #1: complete and within BodyMaxLines -> advertised & verified via real recall.
	hPar1 := parOutcomes[0].persistedStored[0].EvidenceHandles[0]
	if !strings.Contains(parOutcomes[0].persistedStored[0].Content, `recall(query="handle:`+hPar1+`")`) {
		t.Fatalf("parallel #1 expected full handle recovery for %s, got %q", hPar1, parOutcomes[0].persistedStored[0].Content)
	}
	recPar1, err := recallSvc.Answer(t.Context(), recall.Request{Query: "handle:" + hPar1, Caller: caller})
	testutil.FailErr(t, "recall parallel #1", err)
	if recPar1.Resolution != recall.ResolutionMatched || len(recPar1.Hits) != 1 || recPar1.Hits[0].BodyTruncated || strings.Join(recPar1.Hits[0].Body, "\n") != parSmall {
		t.Fatalf("recall parallel #1 mismatch: %+v", recPar1)
	}

	// Parallel #2 (>recall.BodyMaxLines) and #3 (>256 KiB): must NOT advertise full handle recovery.
	for idx, label := range map[int]string{1: "over-BodyMaxLines", 2: "over-256KiB"} {
		storedMsg := parOutcomes[idx].persistedStored[0]
		h := storedMsg.EvidenceHandles[0]
		if strings.Contains(storedMsg.Content, `recall(query="handle:`+h+`")`) {
			t.Fatalf("%s (%s) must NOT advertise full handle recovery: %q", label, h, storedMsg.Content)
		}
		if !strings.Contains(storedMsg.Content, "bounded historical observation") {
			t.Fatalf("%s (%s) expected truthful bounded observation notice, got %q", label, h, storedMsg.Content)
		}
	}
}

func TestOutputViewsA6HandleAuthorityNegativeCases(t *testing.T) {
	loop, sess, outputDir, _, sqlStore, _, dataDir := setupOutputViewLoop(t, 0)
	recallOnlyCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"recall"}))
	smallRaw := "fresh-write-body-" + strings.Repeat("x", 1024)
	handleFull, _, err := sqlStore.Evidence.CommitEvidenceToolResult(t.Context(), sess.ID, dataDir, "write", map[string]any{"path": "a.go"}, smallRaw)
	testutil.FailErr(t, "commit baseline handle", err)

	// Negative ResolveEvidenceHandleFull authority checks: missing, mismatched,
	// cross-session unauthorized, expired/deleted blob, and untrusted payload tags/JSON.
	sumSmall := sha256.Sum256([]byte(smallRaw))
	shaSmall := hex.EncodeToString(sumSmall[:])
	if sqlStore.Evidence.ResolveEvidenceHandleFull(t.Context(), sess.ID, "read#999", shaSmall, int64(len(smallRaw))) {
		t.Fatal("missing handle must not resolve as full")
	}
	wrongSum := sha256.Sum256([]byte("different"))
	if sqlStore.Evidence.ResolveEvidenceHandleFull(t.Context(), sess.ID, handleFull, hex.EncodeToString(wrongSum[:]), int64(len(smallRaw))) {
		t.Fatal("mismatched digest must not resolve as full")
	}
	otherSess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: testdbseed.DefaultProjectID,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create other session for handle auth check", err)
	if sqlStore.Evidence.ResolveEvidenceHandleFull(t.Context(), otherSess.ID, handleFull, shaSmall, int64(len(smallRaw))) {
		t.Fatal("cross-session handle must not resolve as full")
	}
	// Untrusted JSON "evidence_handle" field and untrusted "[handle]" prefix must never confer authority.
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
	untrustedPrefix := "[" + handleFull + "]\n" + smallRaw
	gotPrefix := loop.Tools.truncateToolResultForSessionWithMeta(
		recallOnlyCtx, "command",
		toolResultStorageProjection{content: untrustedPrefix}, untrustedPrefix,
		128, 1<<20, sess,
		toolOutputFitMeta{toolCallID: "call-hp", occurrenceKey: "occ-hp", sessionOutputDir: outputDir},
	)
	if strings.Contains(gotPrefix.content, `recall(query="handle:`+handleFull+`")`) {
		t.Fatalf("untrusted payload handle prefix must not advertise full handle recovery: %q", gotPrefix.content)
	}
	// Expired / deleted backing content blob -> ResolveEvidenceHandleFull returns false.
	var blobDir string
	testutil.FailErr(t, "walk content blobs", filepath.WalkDir(dataDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr == nil && d.IsDir() && d.Name() == "content-blobs" {
			blobDir = p
		}
		return nil
	}))
	if blobDir != "" {
		testutil.FailErr(t, "remove content blobs", os.RemoveAll(blobDir))
		if sqlStore.Evidence.ResolveEvidenceHandleFull(t.Context(), sess.ID, handleFull, shaSmall, int64(len(smallRaw))) {
			t.Fatal("deleted/expired content blob must not resolve as full")
		}
	}
}

func TestOutputViewsA6QuotaFailureHasNoDanglingOutputPath(t *testing.T) {
	loop, sess, outputDir, _, _, _, _ := setupOutputViewLoop(t, 64)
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
	loop, sess, outputDir, _, _, _, _ := setupOutputViewLoop(t, 0)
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

func TestOutputViewsA6DuplicateBannerInPayloadPreservedOnSerialAndParallelCommit(t *testing.T) {
	loop, sess, outputDir, _, _, sqlDB, dataDir := setupOutputViewLoop(t, 0)
	recallOnlyCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"recall"}))
	recallSvc := recall.NewService(sqlDB, dataDir)
	caller := recall.Caller{SessionID: sess.ID, ProjectID: sess.ProjectID}

	checkCommitted := func(t *testing.T, label string, stored api.Message, duplicateInPayload, wantRaw string) {
		t.Helper()
		if len(stored.EvidenceHandles) != 1 {
			t.Fatalf("%s: expected 1 evidence handle, got %+v", label, stored.EvidenceHandles)
		}
		h := stored.EvidenceHandles[0]
		wantFooterNeedle := `recall(query="handle:` + h + `")`
		for _, view := range []struct {
			name string
			body string
		}{
			{"persisted", stored.Content},
			{"provider-visible", stored.ToolResult.Content},
		} {
			// The duplicate banner inside the payload prefix must remain byte-for-byte intact.
			firstIdx := strings.Index(view.body, duplicateInPayload)
			if firstIdx < 0 {
				t.Fatalf("%s (%s): payload duplicate banner was mutated or lost: %q", label, view.name, view.body)
			}
			// The updated host footer must appear AFTER the untouched payload copy.
			footerIdx := strings.LastIndex(view.body, wantFooterNeedle)
			if footerIdx < 0 || footerIdx <= firstIdx {
				t.Fatalf("%s (%s): host footer not updated after payload copy (firstIdx=%d footerIdx=%d): %q", label, view.name, firstIdx, footerIdx, view.body)
			}
			// The stale banner must NOT remain at the trailing host footer.
			if strings.HasSuffix(view.body, duplicateInPayload) {
				t.Fatalf("%s (%s): host footer remained stale: %q", label, view.name, view.body)
			}
		}
		// Real recall query resolves the exact retained screened body.
		recalled, err := recallSvc.Answer(t.Context(), recall.Request{Query: "handle:" + h, Caller: caller})
		testutil.FailErr(t, label+": recall handle", err)
		if recalled.Resolution != recall.ResolutionMatched || len(recalled.Hits) != 1 || recalled.Hits[0].BodyTruncated || strings.Join(recalled.Hits[0].Body, "\n") != wantRaw {
			t.Fatalf("%s: recall mismatch: %+v", label, recalled)
		}
	}

	// 1. Serial commit: payload preview contains an exact copy of initialBanner
	// (plus real retrieval datamark framing check on a second serial call).
	rawSerial := "serial-body-" + strings.Repeat("s", 1024)
	projSerial := loop.Tools.truncateToolResultForSessionWithMeta(
		recallOnlyCtx, "write",
		toolResultStorageProjection{content: rawSerial}, rawSerial,
		256, 1<<20, sess,
		toolOutputFitMeta{toolCallID: "call-dup-ser", occurrenceKey: "occ-dup-ser", sessionOutputDir: outputDir},
	)
	dupBannerSerial := projSerial.spill.initialBanner
	// Prepend an exact copy of initialBanner into the untrusted payload preview
	// while keeping the real host footer at the end.
	serialRun := toolInvocation{content: dupBannerSerial + "\n" + projSerial.content, facts: projSerial.facts}
	serialMsg := loop.Tools.composeToolResultMessage(recallOnlyCtx, sess, sess.ID, api.ToolCall{ID: "call-dup-ser", Name: "write", Args: map[string]any{"path": "dup_serial.go"}}, "asst-dup-1", api.MessageOriginTool, &serialRun)
	lastTS := time.Now().UTC()
	st := &promptLoopTurnState{}
	hist, err := loop.Batch.persistClassifiedToolOutcome(recallOnlyCtx, sess.ID, sess, nil, toolCallOutcome{
		toolName:       "write",
		toolArgs:       map[string]any{"path": "dup_serial.go"},
		toolMsg:        serialMsg,
		handleEligible: true,
		spill:          projSerial.spill,
	}, &lastTS, st)
	testutil.FailErr(t, "serial commit with duplicate banner in payload", err)
	checkCommitted(t, "serial", hist[0], dupBannerSerial, rawSerial)

	// 2. Parallel commit: payload preview contains an exact copy of initialBanner.
	rawPar := "parallel-body-" + strings.Repeat("p", 1024)
	projPar := loop.Tools.truncateToolResultForSessionWithMeta(
		recallOnlyCtx, "write",
		toolResultStorageProjection{content: rawPar}, rawPar,
		256, 1<<20, sess,
		toolOutputFitMeta{toolCallID: "call-dup-par", occurrenceKey: "occ-dup-par", sessionOutputDir: outputDir},
	)
	dupBannerPar := projPar.spill.initialBanner
	parRun := toolInvocation{content: dupBannerPar + "\n" + projPar.content, facts: projPar.facts}
	parCall := api.ToolCall{ID: "call-dup-par", Name: "write", Args: map[string]any{"path": "dup_par.go"}}
	parMsg := loop.Tools.composeToolResultMessage(recallOnlyCtx, sess, sess.ID, parCall, "asst-dup-2", api.MessageOriginTool, &parRun)
	parCommit := newParallelBatchCommit(hist, []api.ToolCall{parCall}, &lastTS, nil, 0, st, sess, sess.ID)
	parOut := toolCallOutcome{
		index:          0,
		toolName:       "write",
		toolArgs:       parCall.Args,
		toolMsg:        parMsg,
		handleEligible: true,
		spill:          projPar.spill,
	}
	loop.Batch.appendParallelResult(recallOnlyCtx, parCommit, &parOut)
	testutil.FailErr(t, "parallel commit with duplicate banner in payload", parOut.err)
	testutil.FailErr(t, "finish parallel commit", loop.Batch.finishParallelToolOutcomes(recallOnlyCtx, parCommit, []toolCallOutcome{parOut}))
	checkCommitted(t, "parallel", parOut.persistedStored[0], dupBannerPar, rawPar)

	// 3. Retrieval datamark-framed message with duplicate banner inside payload
	// also updates strictly at the host closing boundary.
	framedContent := loop.Tools.composeToolResultMessage(recallOnlyCtx, sess, sess.ID, api.ToolCall{ID: "call-dup-ret", Name: "write", Args: map[string]any{"path": "dup_ret.go"}}, "asst-dup-3", api.MessageOriginRetrieval, &serialRun)
	refreshedFramed := loop.Tools.refreshSpillBannerForEvidenceHandle(recallOnlyCtx, sess.ID, hist[0].EvidenceHandles[0], framedContent.Content, projSerial.spill)
	if !strings.Contains(refreshedFramed, dupBannerSerial) {
		t.Fatalf("datamark-framed duplicate payload banner was mutated: %q", refreshedFramed)
	}
	if !strings.Contains(refreshedFramed, `recall(query="handle:`+hist[0].EvidenceHandles[0]+`")`) {
		t.Fatalf("datamark-framed host footer was not updated: %q", refreshedFramed)
	}
}

func TestOutputViewsA6SameSessionOutputAuthorityRemovalDelivery(t *testing.T) {
	loop, sess, outputDir, _, _, _, _ := setupOutputViewLoop(t, 0)
	cmdCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).WithPrograms(func(string) bool { return true }))

	// 1. With output authority present, shortened result publishes @output view.
	firstRaw := strings.Repeat("first-line\n", 140)
	first := loop.Tools.truncateToolResultForSessionWithMeta(
		cmdCtx, "command",
		toolResultStorageProjection{content: firstRaw}, firstRaw,
		256, 64<<10, sess,
		toolOutputFitMeta{toolCallID: "call-auth-1", occurrenceKey: "occ-auth-1", sessionOutputDir: outputDir},
	)
	if !strings.Contains(first.content, "@output/results/") || !strings.Contains(first.content, `"$output/results/`) {
		t.Fatalf("expected @output view with authority present: %q", first.content)
	}

	// 2. On the SAME session after removing output authority (empty
	// sessionOutputDir) while the earlier view/blob remain intact, a subsequent
	// shortened result must NOT advertise a dangling @output/$output path and
	// instead offers only usable recovery (legacy spill_path on command turn,
	// or recall handle on a recall-only turn).
	secondRaw := strings.Repeat("second-line\n", 140)
	second := loop.Tools.truncateToolResultForSessionWithMeta(
		cmdCtx, "command",
		toolResultStorageProjection{content: secondRaw}, secondRaw,
		256, 64<<10, sess,
		toolOutputFitMeta{toolCallID: "call-auth-2", occurrenceKey: "occ-auth-2", sessionOutputDir: ""},
	)
	if strings.Contains(second.content, "@output/results/") || strings.Contains(second.content, "$output/results/") {
		t.Fatalf("subsequent delivery after output authority removal advertised dangling output path: %q", second.content)
	}
	if !strings.Contains(second.content, "tool-output/") {
		t.Fatalf("expected usable legacy spill_path recovery after output authority removal: %q", second.content)
	}
}
