package inject

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/pkg/api"
)

func testInjectRenderer(t *testing.T) *prompts.InjectRenderer {
	t.Helper()
	return prompts.NewInjectRenderer(testPromptEngine(t))
}

func testWorkerCharter(goal string) api.WorkerTaskCharter {
	return api.WorkerTaskCharter{Goal: goal, DoneWhen: []string{"Return grounded results."}}
}

func recallProjectedSchemaForViews(views ...any) map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"record": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"view": map[string]any{
						"type": "string",
						"enum": views,
					},
				},
			},
		},
	}
}

func TestWorkerAssignmentCarriesInventoryIndependentlyOfTheBrief(t *testing.T) {
	inventory := `{"scan_ids":["scan-1"],"groups":[{"id":"group:unmentioned","level":"unknown"}],"next_offset":50}`
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	webReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID:        "web_research",
		Plan:             toolsurface.Compile([]string{"recall"}, nil),
		Offered:          []string{"recall"},
		ProjectedSchemas: map[string]map[string]any{"recall": recallProjectedSchemaForViews("scan.findings")},
	})
	testutil.FailErr(t, "NewReader web_research authorized scan.findings", err)
	if webReader.Facts()["profile_has_recall_scan_findings"] != true {
		t.Fatalf("web_research must authorize scan.findings continuation, got %v", webReader.Facts()["profile_has_recall_scan_findings"])
	}
	out, err := RenderWorkerTaskAssignment(t.Context(), testInjectRenderer(t), WorkerTaskAssignmentInput{
		Reader: webReader, SessionID: "parent", ProjectDir: t.TempDir(), AgentType: "web-researcher", WorkerJobID: "worker",
		Charter: testWorkerCharter("Challenge the single coordinator claim"), Scope: api.TaskScope{Mode: api.TaskScopeModeRead},
		ScanInventory: inventory,
	})
	testutil.FailErr(t, "render inventory assignment", err)
	if !strings.Contains(out, inventory) {
		t.Fatalf("independent inventory missing: %s", out)
	}
	var invPayload struct {
		ScanIDs    []string `json:"scan_ids"`
		NextOffset int      `json:"next_offset"`
	}
	testutil.FailErr(t, "unmarshal inventory payload", json.Unmarshal([]byte(inventory), &invPayload))
	scanIDs := make([]any, len(invPayload.ScanIDs))
	for i, id := range invPayload.ScanIDs {
		scanIDs[i] = id
	}
	stockReg := recall.NewStockRecordRegistry()
	if err := stockReg.ValidateRequest(recallargs.RecordRequest{
		View: "scan.findings",
		Params: map[string]any{
			"scan_ids": scanIDs,
			"kind":     "sca",
			"view":     "groups",
			"offset":   invPayload.NextOffset,
		},
	}); err != nil {
		t.Fatalf("inventory continuation request must satisfy scan.findings contract: %v", err)
	}
	if err := stockReg.ValidateRequest(recallargs.RecordRequest{
		View: "scan.findings",
		Params: map[string]any{
			"scan_ids": scanIDs,
			"kind":     "sca",
			"view":     "groups",
			"offset":   -1,
		},
	}); err == nil {
		t.Fatal("negative offset must fail scan.findings contract validation")
	}
	hasScanFindingsCall := func(text string) bool {
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, inventory) {
				continue
			}
			for _, span := range toolvocab.ExtractInlineBackticks(line) {
				if strings.HasPrefix(strings.TrimSpace(span.Span), "recall(") && strings.Contains(span.Span, "scan.findings") {
					return true
				}
			}
		}
		return false
	}
	if !hasScanFindingsCall(out) {
		t.Fatalf("authorized scan.findings recall continuation missing: %s", out)
	}
	for _, span := range toolvocab.ExtractInlineBackticks(out) {
		if strings.TrimSpace(span.Span) == "scan_query" {
			t.Fatalf("retired scan_query must not appear in structured code spans: %s", out)
		}
	}

	// Without scan.findings authorization on the turn projection, inventory stays intact while continuation is omitted.
	noFindingsReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles: profiles, RootCount: 1, HasGit: true, WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID:        "web_research",
		Plan:             toolsurface.Compile([]string{"recall"}, nil),
		Offered:          []string{"recall"},
		ProjectedSchemas: map[string]map[string]any{"recall": recallProjectedSchemaForViews("scan.list")},
	})
	testutil.FailErr(t, "NewReader web_research without scan.findings", err)
	if noFindingsReader.Facts()["profile_has_recall_scan_findings"] != false {
		t.Fatalf("web_research without scan.findings projected must not authorize scan.findings, got %v", noFindingsReader.Facts()["profile_has_recall_scan_findings"])
	}
	outNoFindings, err := RenderWorkerTaskAssignment(t.Context(), testInjectRenderer(t), WorkerTaskAssignmentInput{
		Reader: noFindingsReader, SessionID: "parent", ProjectDir: t.TempDir(), AgentType: "web-researcher", WorkerJobID: "worker",
		Charter: testWorkerCharter("Challenge the single coordinator claim"), Scope: api.TaskScope{Mode: api.TaskScopeModeRead},
		ScanInventory: inventory,
	})
	testutil.FailErr(t, "render rootless inventory assignment", err)
	if !strings.Contains(outNoFindings, inventory) {
		t.Fatalf("independent inventory must survive when continuation is unauthorized: %s", outNoFindings)
	}
	if hasScanFindingsCall(outNoFindings) {
		t.Fatalf("unauthorized scan.findings continuation must be omitted: %s", outNoFindings)
	}
	for _, span := range toolvocab.ExtractInlineBackticks(outNoFindings) {
		if strings.Contains(span.Span, "scan.findings") {
			t.Fatalf("unauthorized scan.findings view token must be omitted: %s", outNoFindings)
		}
	}
}

func TestRenderWorkerTaskAssignment_rendersStructuredCharter(t *testing.T) {
	out, err := RenderWorkerTaskAssignment(context.Background(), testInjectRenderer(t), WorkerTaskAssignmentInput{
		Reader:     testWorkerReader(t),
		SessionID:  "sess-inject-test",
		ProjectDir: t.TempDir(),
		Charter: api.WorkerTaskCharter{
			Goal:          "Expand engine.py and entities.py",
			SharedContext: "render(state: ViewState): void",
			KnownFacts:    []string{"The engine applies entity updates."},
			Constraints:   []string{"Keep public behavior unchanged."},
			DoneWhen:      []string{"Both modules have focused responsibilities."},
			ContextRefs:   []string{"engine.py", "entities.py"},
		},
		AgentType:   "implementer",
		WorkerJobID: "job-abc-123",
		Scope:       api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"engine.py", "entities.py"}},
	})
	testutil.FailErr(t, "RenderWorkerTaskAssignment", err)
	if strings.Contains(out, "User task (parent session):") {
		t.Fatalf("parent user task must not appear in worker charter:\n%s", out)
	}
	for _, want := range []string{"Goal:", "Expand engine.py", "Constraints:", "render(state: ViewState): void"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing charter section %q in %q", want, out)
		}
	}
}

func TestRenderWorkerTaskAssignmentForwardsAttachmentsWhenBriefSet(t *testing.T) {
	body := strings.Repeat("SECRET-BODY", 80)
	out, err := RenderWorkerTaskAssignment(context.Background(), testInjectRenderer(t), WorkerTaskAssignmentInput{
		Reader:      testWorkerReader(t),
		SessionID:   "sess-inject-test",
		ProjectDir:  t.TempDir(),
		Charter:     testWorkerCharter("Analyze only the attached 33MB browser timeline JSON."),
		AgentType:   "repo-researcher",
		WorkerJobID: "job-attach-1",
		Scope:       api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"."}},
		Attachments: []promptattach.ForwardedAttachment{{
			Filename:  "127.0.0.1-recording.json",
			MIME:      "application/json",
			Path:      "prompt-attachments/b3a260fb/127.0.0.1-recording.json",
			SizeBytes: 33309898,
			Kind:      promptattach.ForwardedPayload,
		}},
	})
	testutil.FailErr(t, "RenderWorkerTaskAssignment", err)
	if strings.Contains(out, "User task (parent session):") {
		t.Fatalf("parent user task must not appear in worker charter:\n%s", out)
	}
	if strings.Contains(out, body) || strings.Contains(out, "SECRET-BODY") {
		t.Fatalf("assignment must not copy attachment body:\n%s", out)
	}
	if !strings.Contains(out, "127.0.0.1-recording.json") {
		t.Fatalf("missing filename:\n%s", out)
	}
	if !strings.Contains(out, "prompt-attachments/b3a260fb/127.0.0.1-recording.json") {
		t.Fatalf("missing host-data path:\n%s", out)
	}
	if !strings.Contains(out, "33309898") {
		t.Fatalf("missing size:\n%s", out)
	}
	if !strings.Contains(out, `command(command="jq . prompt-attachments/b3a260fb/127.0.0.1-recording.json")`) {
		t.Fatalf("missing jq hint:\n%s", out)
	}
}

func TestWorkerAssignmentCarriesCoverageIndependentlyOfClaims(t *testing.T) {
	assignment := reviewcoverage.Assign(reviewcoverage.Facts{Gaps: []reviewcoverage.Fact{{ID: "gap/all", Kind: "partial", FileCount: 654, Paths: []string{"server/entry.go"}}}}, api.CoverageReview{Revision: "candidate"}, "check")
	in := WorkerTaskAssignmentInput{Reader: testWorkerReader(t), SessionID: "parent", ProjectDir: t.TempDir(), AgentType: "reviewer", WorkerJobID: "job", Charter: testWorkerCharter("Challenge one claim"), CoverageAssignment: &reviewcoverage.Binding{Subject: assignment, CoverageRequired: true}}
	out, err := RenderWorkerTaskAssignment(t.Context(), testInjectRenderer(t), in)
	testutil.FailErr(t, "render coverage assignment", err)
	page, _, err := reviewcoverage.Page(assignment, 0, 50)
	testutil.FailErr(t, "page coverage assignment", err)
	raw, err := json.Marshal(page)
	testutil.FailErr(t, "encode coverage assignment", err)
	if !strings.Contains(out, string(raw)) {
		t.Fatal("host scope lost from assignment")
	}
	in.CoverageAssignment = nil
	out, err = RenderWorkerTaskAssignment(t.Context(), testInjectRenderer(t), in)
	testutil.FailErr(t, "render ordinary assignment", err)
	if strings.Contains(out, assignment.Facts.Revision) {
		t.Fatal("ordinary worker inherited coverage contract")
	}
}

func TestWorkerAssignmentPagesLargeSubjects(t *testing.T) {
	binding := reviewcoverage.Binding{ID: "job", CoverageRequired: true, Subject: reviewcoverage.Assignment{Facts: reviewcoverage.Facts{Revision: "retained"}}}
	for i := 0; i < 51; i++ {
		binding.Subject.Facts.Obligations = append(binding.Subject.Facts.Obligations, reviewcoverage.Fact{ID: fmt.Sprintf("area/%d", i)})
	}
	data := BuildWorkerTaskAssignmentData(t.Context(), WorkerTaskAssignmentInput{CoverageAssignment: &binding})
	var page reviewcoverage.BindingPage
	testutil.FailErr(t, "decode paged prompt context", json.Unmarshal([]byte(data.CoverageAssignment), &page))
	if page.ID != "job" || page.NextCursor != "50" || len(page.Subject.Facts.Obligations) != 50 || page.Subject.Facts.Revision != "retained" {
		t.Fatalf("invalid paged context: %+v", page)
	}
	if len(binding.Subject.Facts.Obligations) != 51 {
		t.Fatal("projection mutated stored subject")
	}
}

func TestRenderWorkerTaskAssignmentLinkedCheckoutOrientation(t *testing.T) {
	projectDir := t.TempDir()
	wtDir := filepath.Join(projectDir, "worktree")
	testutil.FailErr(t, "mkdir worktree", os.MkdirAll(wtDir, 0o755))
	testutil.FailErr(t, "write worktree .git", os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: /real/repo/.git/worktrees/wt\n"), 0o644))

	out, err := RenderWorkerTaskAssignment(t.Context(), testInjectRenderer(t), WorkerTaskAssignmentInput{
		Reader:      testWorkerReader(t),
		SessionID:   "sess-linked",
		ProjectDir:  projectDir,
		Charter:     testWorkerCharter("Update worktree/main.go"),
		AgentType:   "implementer",
		WorkerJobID: "job-linked",
		Scope:       api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"worktree/main.go"}},
	})
	testutil.FailErr(t, "RenderWorkerTaskAssignment", err)
	if !strings.Contains(out, "without VCS access in this workspace") || !strings.Contains(out, "read-scoped leg or the coordinator") {
		t.Fatalf("missing linked checkout orientation in assignment:\n%s", out)
	}
}
