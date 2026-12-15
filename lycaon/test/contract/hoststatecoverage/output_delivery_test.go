package hoststatecoverage_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type deliveryFixture struct {
	data     string
	dirs     map[bool]scratch.Directories
	feedback *policyfeedback.Service
	views    *outputviews.Manager
	recall   *recall.Service
}

func newDeliveryFixture(t *testing.T) *deliveryFixture {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(nil) })
	data := t.TempDir()
	db := testdbfixture.OpenPath(t, filepath.Join(data, "store.db"))
	workspace := t.TempDir()
	testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, workspace)
	testdbseed.InsertSession(t, db, "coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, db, "worker", "coord")
	repos := store.NewSQL(db)
	repos.SetDataDir(data)
	f := &deliveryFixture{data: workspace, dirs: make(map[bool]scratch.Directories), feedback: policyfeedback.New(),
		views: outputviews.New(db, data, outputviews.DefaultMaxSessionOutputBytes), recall: recall.NewService(db, data)}
	f.feedback.SetRenderer(oar.NewRenderer(nil, nil))
	f.feedback.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
		DataDir: data, OutputViews: f.views, CommitAdvisoryEvidence: repos.Evidence.CommitAdvisoryDetail,
		ScreenText: func(_ context.Context, _ string, text string) (string, error) { return text, nil },
	})
	for worker, id := range map[bool]string{false: "coord", true: "worker"} {
		dirs, err := scratch.New(data).Ensure(id)
		contractcheck.FailErr(t, "ensure separate session roots", err)
		f.dirs[worker] = dirs
	}
	return f
}

// This transport test uses an overflowing advisory to carry a reach list.
// The source navigation and app suites exercise actual policy selection.
func outputDecision(state string) *oar.Decision {
	cov := navcapture.ReachCoverage{ManifestEnumerated: true, EligibleFiles: 31, AnalyzedFiles: 30, State: "partial"}
	switch state {
	case "complete":
		cov.Complete = true
		cov.State = "complete"
		cov.AnalyzedFiles++
	case "building":
		cov.PendingFiles = 1
	case "terminal-partial":
		cov.SkippedFiles = 1
	}
	result := navcapture.ReachResult{Coverage: cov, DistinctFiles: 30, DistinctSites: 30}
	items := make([]string, 30)
	for i := range items {
		items[i] = fmt.Sprintf("dir/subdir/file_with_a_long_name_%02d.go", i)
		result.Rows = append(result.Rows, navcapture.ReachRow{Path: items[i], Name: "Resolve", Line: 12})
	}
	detail := sourcenav.FormatReachList(sourcenav.ReachListInput{Result: result})
	return &oar.Decision{Effect: oarcore.EffectWarn, Category: "informational", Code: toolrejection.GrepStoppedFilesCode,
		Data: map[string]any{"grep_stopped_inputs": items, "grep_stopped_count": len(items), "grep_stopped_inputs_complete": cov.Complete},
		Copy: map[string]string{"message": "Search stopped", "what": detail, "cause": "Search budget reached."}}
}

func (f *deliveryFixture) deliver(t *testing.T, seed hoststate.OutputSeed, turn hoststate.OutputTurn, key string) string {
	t.Helper()
	ctx := guidance.WithAdvisoryDeliveryMeta(toolreach.WithRequest(t.Context(), turn.Reach), guidance.AdvisoryDeliveryMeta{
		SessionID: turn.Session, ProjectID: testdbseed.DefaultProjectID, SessionOutputDir: turn.OutputDir,
		ToolName: "command", ToolCallID: key, OccurrenceKey: key, Revision: key,
		Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})
	decision := outputDecision(seed.Catalog)
	const original = "result"
	wire, facts := f.feedback.DeliverPostToolResult(ctx, oar.AnchorToolPost, original, &oar.PipelineResult{Enforced: true, Decision: decision})
	details := facts.FeedbackFor(decision.Code).Details
	path, _ := details["advisory_output_path"].(string)
	handle, _ := details["advisory_evidence_handle"].(string)
	wantPath := seed.Grant == "ready" && (seed.Command || seed.Python)
	hasFile := strings.Contains(wire, "@output/")
	hasWindow := strings.Contains(wire, "advisory#")
	if !strings.HasPrefix(wire, original+"\n") || len(wire)-len(original) > guidance.OptionalPostInvokeCeiling(decision.Code) ||
		(path != "") != (seed.Grant == "ready") || handle == "" || hasFile != wantPath || hasFile && !strings.Contains(wire, path) ||
		hasWindow && !seed.Window || !wantPath && hasWindow != seed.Window || hasWindow && !strings.Contains(wire, handle) {
		t.Fatalf("seed %+v path=%q handle=%q result=%q", seed, path, handle, wire)
	}
	checkProviderDelivery(t, seed, wire, facts)
	if seed.Grant == "ready" && seed.Catalog == "complete" && seed.Scratch {
		meta := guidance.AdvisoryDeliveryMetaFromContext(ctx)
		meta.Budget.Record(strings.Repeat("x", guidance.MaxCombinedOptionalPostInvokeWarnBytes), false)
		meta.OccurrenceKey += "-spent"
		spent, retained := f.feedback.DeliverPostToolResult(guidance.WithAdvisoryDeliveryMeta(ctx, meta), oar.AnchorToolPost, original, &oar.PipelineResult{Enforced: true, Decision: decision})
		if spent != original || retained.FeedbackFor(decision.Code).Details["advisory_evidence_handle"] == nil {
			t.Fatalf("seed %+v did not retain omitted advisory separately", seed)
		}
		checkProviderDelivery(t, seed, spent, retained)
	}
	if hasWindow {
		caller := recall.Caller{SessionID: turn.Session, ProjectID: testdbseed.DefaultProjectID}
		if seed.Worker {
			caller.ParentSessionID = "coord"
		}
		start := 1
		response, err := f.recall.Answer(ctx, recall.Request{Query: "handle:" + handle,
			Caller: caller, Window: &recall.WindowRequest{StartLine: &start}})
		contractcheck.FailErr(t, "resolve advertised advisory", err)
		if response.Window == nil || response.Window.Status != recall.WindowStatusOK || response.Window.CaptureComplete != (seed.Catalog == "complete") {
			t.Fatalf("seed %+v incorrect recalled coverage %+v", seed, response.Window)
		}
		var text strings.Builder
		for _, segment := range response.Window.Segments {
			for _, line := range segment.Lines {
				text.WriteString(line.Text)
			}
		}
		checkDeliveryBody(t, seed, text.String(), key)
	}
	return path
}

// The transcript appends structured feedback after formatting the inline
// warning. It must not restore a withheld pointer or an omitted detail list.
func checkProviderDelivery(t *testing.T, seed hoststate.OutputSeed, wire string, facts guidance.ToolResultFacts) {
	t.Helper()
	result := guidance.ComposeToolResult(wire, facts, nil)
	result.Tool, result.ToolCallID = "command", "call"
	msg := api.Message{ID: "output", Role: api.MessageRoleTool, Origin: api.MessageOriginTool,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Content: wire, ToolResult: result}
	audience := transcript.AudiencePublisher
	if seed.Worker {
		audience = transcript.AudiencePrivate
	}
	messages := transcript.ProjectFor(audience, []api.Message{msg})
	if len(messages) == 0 || strings.TrimSpace(messages[len(messages)-1].Content) == "" {
		t.Fatalf("seed %+v lost the tool result during projection", seed)
	}
	provider := messages[len(messages)-1].Content
	details := facts.FeedbackFor(toolrejection.GrepStoppedFilesCode).Details
	for _, field := range []string{"advisory_output_path", "advisory_evidence_handle"} {
		pointer, _ := details[field].(string)
		if pointer != "" && strings.Contains(wire, pointer) && !strings.Contains(provider, pointer) {
			t.Fatalf("seed %+v lost authorized %s %q during projection", seed, field, pointer)
		}
	}
	for _, token := range []string{"@output/", "advisory#", "file_with_a_long_name_29.go"} {
		if strings.Count(provider, token) > strings.Count(wire, token) {
			t.Fatalf("seed %+v restored withheld %q through provider metadata", seed, token)
		}
	}
}

func checkDeliveryBody(t *testing.T, seed hoststate.OutputSeed, body, key string) {
	t.Helper()
	counts := map[string]string{"complete": "analyzed=31 eligible=31 pending=0 skipped=0", "building": "analyzed=30 eligible=31 pending=1 skipped=0", "terminal-partial": "analyzed=30 eligible=31 pending=0 skipped=1"}
	if !strings.Contains(body, key) || !strings.Contains(body, counts[seed.Catalog]) {
		t.Fatalf("seed %+v wrong retained occurrence or coverage %q in %.260q", seed, key, body)
	}
}

func TestSessionOutputDeliveryMatrix(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	f := newDeliveryFixture(t)
	seeds := hoststate.OutputSeeds()
	seen := map[hoststate.OutputSeed]bool{}
	var previous string
	var probes []outputProbe
	for i, seed := range seeds {
		if seen[seed] {
			t.Fatalf("duplicate output seed %+v", seed)
		}
		seen[seed] = true
		dirs := f.dirs[seed.Worker]
		turn, err := hoststate.ResolveOutputSeed(t.Context(), seed, dirs.Scratch, dirs.Output)
		contractcheck.FailErr(t, "resolve frozen output request", err)
		if turn.Reach.RecallViewAllowed("job.output") != seed.Record || turn.Reach.Program("cat") != seed.Command ||
			(turn.Reach.Status("python") == toolreach.Callable) != seed.Python || (turn.ScratchDir != "") != seed.Scratch {
			t.Fatalf("seed %+v resolved inconsistent reader authority %v", seed, turn.Reach.OfferedNames())
		}
		key := fmt.Sprintf("delivery-%03d", i)
		path := f.deliver(t, seed, turn, key)
		if seed.Grant == "ready" {
			previous = path
		}
		if seed.Grant == "revoked" {
			if _, err := os.Stat(filepath.Join(dirs.Output, strings.TrimPrefix(previous, "@output/"))); err != nil {
				t.Fatalf("revocation erased retained file: %v", err)
			}
		}
		if seed.Grant == "absent" {
			previous = "@output/results/missing/body.txt"
		}
		f.checkNative(t, seed, turn, previous, key)
		if seed.Python {
			probes = append(probes, outputProbe{seed, turn, previous, key})
		}
	}
	if len(seen) != 576 || len(probes) != 288 {
		t.Fatalf("incomplete matrix: %d cells and %d Python probes", len(seen), len(probes))
	}
	t.Run("portable-python", func(t *testing.T) { checkPythonOutputs(t, probes) })
}
