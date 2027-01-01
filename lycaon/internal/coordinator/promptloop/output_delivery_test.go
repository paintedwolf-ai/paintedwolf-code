package promptloop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/internal/zstdcodec"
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
			PolicyCode: stockPolicyCode,
			BlockPlane: &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(nil, nil)},
		},
	})
	for _, code := range []policycode.Code{policycode.ToolResultTooLarge, policycode.ToolOutputSpillCapExceeded, policycode.ToolOutputSpillUnavailable} {
		rule, _ := rules.Get(code.String())
		rule.OnFire = []oar.OnFireAction{oar.OnFireIncrementCounter}
		for _, outcome := range []api.ToolResultOutcome{api.ToolResultOutcomeCompleted, api.ToolResultOutcomeError} {
			t.Run(code.String()+"/"+string(outcome), func(t *testing.T) {
				sess := &api.Session{ID: t.Name()}
				run := toolInvocation{invoked: true, facts: (guidance.ToolResultFacts{Outcome: outcome}).WithCode(policycode.ToolOutputTruncated), captures: toolCaptures{callRecord: callRecord{ownerRef: "existing-operation"}}}
				if outcome == api.ToolResultOutcomeError {
					run.failure = &api.InvocationFailure{Code: "ORIGINAL_FAILURE", Class: api.FailureClassOwnerError}
				}
				data := map[string]any{"bytes": 2048, "cap": 1024}
				got := loop.Tools.refuseOutputDelivery(t.Context(), sess, api.ToolCall{Name: "command"}, tools.ToolContext{Identity: tools.InvocationIdentity{Agent: "coordinator"}}, run, code, data)
				details := got.facts.FeedbackFor(code).Details
				if got.facts.PrimaryCode() != code || !got.facts.HasCode(policycode.ToolOutputTruncated) {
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
			PolicyCode: stockPolicyCode,
			DataDir:    t.TempDir(),
		},
	})
	content := `{"truncated":true,"value":"` + strings.Repeat("x", 2048) + `"}`
	got := loop.Tools.truncateToolResultForSession(t.Context(), "command", toolResultStorageProjection{content: content}, content, 128, 1024, &api.Session{ID: "session", ProjectID: "project"})
	if got.reject == nil || got.reject.Code != policycode.ToolOutputSpillCapExceeded {
		t.Fatalf("spill observation = %+v", got)
	}
	if got.content != "" || got.limit.Spilled || !got.facts.PrimaryCode().IsZero() {
		t.Fatalf("unadmitted spill claimed delivery before occurrence evaluation: %+v", got)
	}
}

func TestGitDiffRetainsOriginalHunksBeforeClipping(t *testing.T) {
	dir := t.TempDir()
	diff := strings.Repeat("+observed before mutation\n", 1000)
	raw, err := git.MarshalDiffToolResponse(git.DiffToolResponse{MaxBytes: 100, Files: []git.DiffToolEntry{{Path: "a.go", Diff: diff}, {Path: "b.go", Diff: "+later\n"}}, FilesTotal: 2})
	testutil.FailErr(t, "marshal diff", err)
	out, reject := projectGitDiff(t.Context(), dir, tooloutput.Screened(raw), 0)
	if reject != nil {
		t.Fatalf("projection rejected: %+v", reject)
	}
	var got git.DiffToolResponse
	testutil.FailErr(t, "decode projection", json.Unmarshal([]byte(out), &got))
	if len(got.Files) != 1 || got.NextOffset == nil || *got.NextOffset != 1 || !got.Files[0].DiffTruncated || got.Files[0].DiffLines != 1000 {
		t.Fatalf("bad continuation: %+v", got)
	}
	for _, path := range []string{got.WireSpillPath, got.Files[0].DiffSpillPath} {
		stored, err := os.ReadFile(tooloutput.DiskPath(dir, path))
		testutil.FailErr(t, "read retained observation", err)
		body, err := zstdcodec.Decompress(stored)
		testutil.FailErr(t, "decode retained observation", err)
		if path == got.Files[0].DiffSpillPath && string(body) != diff {
			t.Fatal("raw hunks changed")
		}
		if path == got.WireSpillPath && !strings.Contains(string(body), "b.go") {
			t.Fatal("full page lost later file")
		}
	}
}

func TestGitDiffLargeHunksRetainExactObservation(t *testing.T) {
	dir := t.TempDir()
	diff := strings.Repeat("+captured original line\n", readcaps.MaxFileBytes/20)
	file := git.DiffToolEntry{Path: "large.txt", Diff: diff}
	if reject := retainDiffHunks(t.Context(), dir, &file, 0); reject != nil {
		t.Fatalf("retain large hunks: %+v", reject)
	}
	stored, err := os.ReadFile(tooloutput.DiskPath(dir, file.DiffSpillPath))
	testutil.FailErr(t, "read retained hunks", err)
	body, err := zstdcodec.Decompress(stored)
	testutil.FailErr(t, "decode retained hunks", err)
	if string(body) != diff {
		t.Fatal("lost original hunks above the project-file read limit")
	}
}

func TestGitDiffDoesNotDiscardWithoutRecovery(t *testing.T) {
	raw, err := git.MarshalDiffToolResponse(git.DiffToolResponse{MaxBytes: 10, Files: []git.DiffToolEntry{{Path: "a", Diff: strings.Repeat("x", 100)}}})
	testutil.FailErr(t, "marshal diff", err)
	if _, reject := projectGitDiff(t.Context(), "", tooloutput.Screened(raw), 0); reject == nil {
		t.Fatal("clipped without recovery storage")
	}
	if _, reject := projectGitDiff(t.Context(), t.TempDir(), tooloutput.Screened(raw), 20); reject == nil {
		t.Fatal("ignored spill cap")
	}
}

func TestGitDiffSpillsOnlyScreenedHunks(t *testing.T) {
	dir := t.TempDir()
	loop := NewPromptLoop(PromptLoopDeps{
		Tools: ToolsDeps{
			PolicyCode: stockPolicyCode,
			DataDir:    dir,
		},
		Projection: ProjectionDeps{
			RedactMessageForStorage: testStorageRedactor,
		},
	})
	diff := strings.Repeat("+unchanged\n", 100) + "+" + storageBoundarySecret + "\n"
	raw, err := git.MarshalDiffToolResponse(git.DiffToolResponse{MaxBytes: 100, Files: []git.DiffToolEntry{{Path: "secret.env", Diff: diff}}, FilesTotal: 1})
	testutil.FailErr(t, "marshal sensitive diff", err)
	projection := loop.Projection.projectToolResultForStorage(t.Context(), raw, nil)
	sess := &api.Session{ID: "screened-git", ProjectID: testdbseed.DefaultProjectID}
	got := loop.Tools.truncateToolResultForSession(t.Context(), "git_diff", projection, raw, 64000, 0, sess)
	if got.reject != nil {
		t.Fatalf("screened diff rejected: %+v", got.reject)
	}
	exposure.Absent(t, got.content, storageBoundarySecret)
	spillPaths := tooloutput.SpillPaths(got.content)
	if len(spillPaths) == 0 {
		t.Fatalf("expected at least one spill path in truncated git diff: %q", got.content)
	}
	for _, rel := range spillPaths {
		stored, err := os.ReadFile(tooloutput.DiskPath(project.HostDataDir(dir, sess.ProjectID), rel))
		testutil.FailErr(t, "read screened spill", err)
		body, err := zstdcodec.Decompress(stored)
		testutil.FailErr(t, "decode screened spill", err)
		if !strings.Contains(string(body), "+unchanged") {
			t.Fatalf("spill %q missing retained hunks: %q", rel, string(body))
		}
		assertNoSecretFragment(t, "retained Git observation", string(body))
	}
}
