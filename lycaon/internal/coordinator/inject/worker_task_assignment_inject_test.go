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
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func testInjectRenderer(t *testing.T) *prompts.InjectRenderer {
	t.Helper()
	return prompts.NewInjectRenderer(testPromptEngine(t))
}

func testWorkerCharter(goal string) api.WorkerTaskCharter {
	return api.WorkerTaskCharter{Goal: goal, DoneWhen: []string{"Return grounded results."}}
}

func TestWorkerAssignmentCarriesInventoryIndependentlyOfTheBrief(t *testing.T) {
	inventory := `{"scan_ids":["scan-1"],"groups":[{"id":"group:unmentioned","level":"unknown"}],"next_offset":50}`
	out, err := RenderWorkerTaskAssignment(t.Context(), testInjectRenderer(t), WorkerTaskAssignmentInput{
		Reader: testWorkerReader(t), SessionID: "parent", ProjectDir: t.TempDir(), AgentType: "web-researcher", WorkerJobID: "worker",
		Charter: testWorkerCharter("Challenge the single coordinator claim"), Scope: api.TaskScope{Mode: api.TaskScopeModeRead},
		ScanInventory: inventory,
	})
	testutil.FailErr(t, "render inventory assignment", err)
	if !strings.Contains(out, inventory) || !strings.Contains(out, "scan_query") {
		t.Fatalf("independent inventory or continuation tool missing: %s", out)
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

func TestWorkerCharterValuesReachEveryReaderWholeAndOnce(t *testing.T) {
	renderer := testInjectRenderer(t)
	charter := api.WorkerTaskCharter{
		Goal:          "primary-goal-token",
		KnownFacts:    []string{"primary-fact-token"},
		Constraints:   []string{"primary-constraint-token"},
		DoneWhen:      []string{"primary-done-token"},
		ContextRefs:   []string{"primary-ref-token"},
		SharedContext: "primary-shared-token",
		Supplement: &api.WorkerTaskCharter{
			Goal:          "supplement-goal-token",
			KnownFacts:    []string{"supplement-fact-token"},
			Constraints:   []string{"supplement-constraint-token"},
			DoneWhen:      []string{"supplement-done-token"},
			ContextRefs:   []string{"supplement-ref-token"},
			SharedContext: "supplement-shared-token",
		},
	}
	values := []string{
		"primary-goal-token", "primary-fact-token", "primary-constraint-token",
		"primary-done-token", "primary-ref-token", "primary-shared-token",
		"supplement-goal-token", "supplement-fact-token", "supplement-constraint-token",
		"supplement-done-token", "supplement-ref-token", "supplement-shared-token",
	}

	assignment, err := RenderWorkerTaskAssignment(t.Context(), renderer, WorkerTaskAssignmentInput{
		Reader: testWorkerReader(t), SessionID: "sess-charter", ProjectDir: t.TempDir(),
		Charter: charter, AgentType: "implementer", WorkerJobID: "job-charter",
		Scope: api.TaskScope{Mode: api.TaskScopeModeRead},
	})
	testutil.FailErr(t, "RenderWorkerTaskAssignment", err)

	round, err := RenderWorkerRoundBlock(t.Context(), renderer, "sess-charter", WorkerRoundFrame{
		Ordinal: 1, Charter: charter,
	})
	testutil.FailErr(t, "RenderWorkerRoundBlock", err)
	if round.Messages == "" {
		t.Fatal("RenderWorkerRoundBlock produced empty messages")
	}

	for name, rendered := range map[string]string{"assignment": assignment, "round": round.Messages} {
		for _, v := range values {
			if count := strings.Count(rendered, v); count != 1 {
				t.Fatalf("%s: value %q appeared %d times, want 1\n%s", name, v, count, rendered)
			}
		}
	}

	empty, _, err := RenderWorkerCharter(t.Context(), renderer, api.WorkerTaskCharter{})
	testutil.FailErr(t, "RenderWorkerCharter empty", err)
	if empty != "" {
		t.Fatalf("empty charter rendered %q", empty)
	}
}

func TestCutListsCarryCountsThroughRealProducers(t *testing.T) {
	renderer := testInjectRenderer(t)
	facts := make([]string, MaxCharterItems+3)
	for i := range facts {
		facts[i] = fmt.Sprintf("fact-%03d", i)
	}
	out, err := RenderWorkerTaskAssignment(t.Context(), renderer, WorkerTaskAssignmentInput{
		Reader: testWorkerReader(t), SessionID: "sess-cut", ProjectDir: t.TempDir(),
		Charter:   api.WorkerTaskCharter{Goal: "g", DoneWhen: []string{"d"}, KnownFacts: facts},
		AgentType: "implementer", WorkerJobID: "job-cut",
		Scope: api.TaskScope{Mode: api.TaskScopeModeRead},
	})
	testutil.FailErr(t, "RenderWorkerTaskAssignment", err)
	for _, want := range []string{fmt.Sprintf("%d", MaxCharterItems), fmt.Sprintf("%d", MaxCharterItems+3), "3"} {
		if !strings.Contains(out, want) {
			t.Fatalf("assignment missing cut-list count %q:\n%s", want, out)
		}
	}

	over := 65
	checklist := make([]string, over)
	for i := range checklist {
		checklist[i] = fmt.Sprintf("step-%03d", i)
	}
	legOut, err := RenderWorkerLegInject(t.Context(), renderer, testWorkerReader(t), "sess-leg-cut", WorkerLegContext{
		LegID: "leg-1", AgentType: "implementer", WorkflowID: "implement", PhaseID: "execute",
		Checklist: checklist,
	})
	testutil.FailErr(t, "RenderWorkerLegInject", err)
	if !strings.Contains(legOut, "64") || !strings.Contains(legOut, "1") {
		t.Fatalf("worker-leg missing cut-list counts:\n%s", legOut)
	}
}

func TestRenderWorkerRoundBlockPreservesBriefWithLongCharterList(t *testing.T) {
	renderer := testInjectRenderer(t)
	facts := make([]string, 260)
	for i := range facts {
		facts[i] = fmt.Sprintf("f%d", i)
	}
	suppFacts := make([]string, MaxCharterItems+2)
	for i := range suppFacts {
		suppFacts[i] = fmt.Sprintf("sf%d", i)
	}
	block, err := RenderWorkerRoundBlock(t.Context(), renderer, "sess-long-list", WorkerRoundFrame{
		Ordinal: 1,
		Charter: api.WorkerTaskCharter{
			Goal:       "keep the brief",
			KnownFacts: facts,
			DoneWhen:   []string{"done"},
			Supplement: &api.WorkerTaskCharter{
				Goal:       "keep the supplement",
				KnownFacts: suppFacts,
				DoneWhen:   []string{"supp done"},
			},
		},
		Instructions: []WorkerMessageLine{{Worker: "coordinator", Seq: 1, Body: "keep the instructions"}},
	})
	testutil.FailErr(t, "RenderWorkerRoundBlock", err)
	if block.Header == "" || !strings.Contains(block.Messages, "keep the brief") || !strings.Contains(block.Messages, "keep the supplement") || !strings.Contains(block.Messages, "keep the instructions") {
		t.Fatalf("long charter list dropped round block: header=%q messages=%q", block.Header, block.Messages)
	}
	for _, want := range []string{"260", fmt.Sprintf("%d", MaxCharterItems+2)} {
		if !strings.Contains(block.Header, want) {
			t.Fatalf("round header missing cut-list count %q:\n%s", want, block.Header)
		}
	}
	if _, err := RenderWorkerRoundBlock(t.Context(), nil, "sess-nil", WorkerRoundFrame{
		Ordinal: 1, Charter: api.WorkerTaskCharter{Goal: "needs renderer"},
	}); err == nil {
		t.Fatal("expected error when rendering non-empty round block without renderer")
	}
	if _, _, err := RenderWorkerCharter(t.Context(), nil, api.WorkerTaskCharter{Goal: "needs renderer"}); err == nil {
		t.Fatal("expected error when rendering non-empty charter without renderer")
	}
}
