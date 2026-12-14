package inject

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/configlayout"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// testPromptEngine loads bundled prompts from the module root.
func testPromptEngine(t *testing.T) *prompts.FileTemplateEngine {
	t.Helper()
	return prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
}

func TestCoordinationProtocolInWorkerTaskAssignment(t *testing.T) {
	workerReader := testWorkerReader(t)
	out, err := RenderWorkerTaskAssignment(context.Background(), testInjectRenderer(t), WorkerTaskAssignmentInput{
		Reader:      workerReader,
		SessionID:   "sess-inject-test",
		ProjectDir:  t.TempDir(),
		Charter:     testWorkerCharter("Add auth middleware"),
		AgentType:   "implementer",
		WorkerJobID: "job-login-7",
		Scope:       api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"auth.go"}},
	})
	testutil.FailErr(t, "RenderWorkerTaskAssignment", err)
	if workerReader.Facts()["profile_has_recall_shared_findings"] != true {
		t.Fatal("expected worker reader to permit shared.findings recall view")
	}
	for _, want := range []string{
		"record_finding",
		"shared.findings",
		"Sibling edits never appear here live.",
	} {
		if !strings.Contains(strings.ToLower(out), strings.ToLower(want)) {
			t.Fatalf("worker assignment missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, "read_findings") {
		t.Fatalf("worker assignment still names retired read_findings: %s", out)
	}

	// Generic recall present with shared.findings view denied must omit shared.findings advice.
	deniedProfiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	for i := range deniedProfiles {
		if deniedProfiles[i].ID == "implement" {
			p := deniedProfiles[i]
			denies := map[string]bool{}
			for k, v := range p.RecallViewDenies {
				denies[k] = v
			}
			denies["shared.findings"] = true
			p.RecallViewDenies = denies
			deniedProfiles[i] = p
		}
	}
	deniedReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  deniedProfiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "implement",
		Offered:   []string{"recall", "record_finding", "command"},
		Declared:  true,
	})
	testutil.FailErr(t, "deniedReader", err)
	if deniedReader.Facts()["profile_has_recall_query"] != true || deniedReader.Facts()["profile_has_recall_shared_findings"] == true {
		t.Fatalf("expected generic recall without shared.findings: query=%v shared_findings=%v",
			deniedReader.Facts()["profile_has_recall_query"], deniedReader.Facts()["profile_has_recall_shared_findings"])
	}
	deniedOut, err := RenderWorkerTaskAssignment(context.Background(), testInjectRenderer(t), WorkerTaskAssignmentInput{
		Reader:      deniedReader,
		SessionID:   "sess-inject-test",
		ProjectDir:  t.TempDir(),
		Charter:     testWorkerCharter("Add auth middleware"),
		AgentType:   "implementer",
		WorkerJobID: "job-login-7",
		Scope:       api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"auth.go"}},
	})
	testutil.FailErr(t, "RenderWorkerTaskAssignment denied shared.findings", err)
	if strings.Contains(deniedOut, "shared.findings") || strings.Contains(deniedOut, "read_findings") {
		t.Fatalf("worker assignment with shared.findings denied leaked findings reader advice: %s", deniedOut)
	}
	if !strings.Contains(deniedOut, "record_finding") {
		t.Fatalf("worker assignment with shared.findings denied dropped record_finding: %s", deniedOut)
	}
	if strings.Contains(out, "pack_board(finding") {
		t.Fatalf("worker assignment still teaches pack_board findings: %s", out)
	}
	mounted, err := RenderWorkerTaskAssignment(context.Background(), testInjectRenderer(t), WorkerTaskAssignmentInput{
		Reader:            workerReader,
		SessionID:         "sess-inject-test",
		ProjectDir:        t.TempDir(),
		Charter:           testWorkerCharter("Add auth middleware"),
		WorkerName:        "auth-impl",
		RoundInstructions: "Also wire middleware tests.",
		ViewKind:          "mounted",
		AgentType:         "implementer",
		WorkerJobID:       "job-login-8",
		Scope:             api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"auth.go"}},
	})
	testutil.FailErr(t, "RenderWorkerTaskAssignment mounted", err)
	if strings.Contains(mounted, "Sibling edits never appear here live.") {
		t.Fatalf("mounted view claimed sibling edits never appear live: %s", mounted)
	}
	if !strings.Contains(mounted, "auth-impl") || !strings.Contains(mounted, "Also wire middleware tests.") {
		t.Fatalf("mounted assignment missing worker name or round instructions: %s", mounted)
	}

	var named []api.BoardWorker
	for i := range packboard.MaxOrientationWorkers + 3 {
		named = append(named, api.BoardWorker{Name: fmt.Sprintf("w-%02d", i), AgentType: "implementer", State: api.WorkerStateWorking})
	}
	coordReader := testCoordReader(t)
	boardData := BuildBoardInjectData(coordReader, api.BoardSnapshot{Workers: &api.BoardWorkersSlice{"workers": named}}, packboard.InjectScopeFull, false, false, time.Now().UTC())
	boardMap, err := BoardInjectToMap(boardData)
	testutil.FailErr(t, "BoardInjectToMap", err)
	if boardData.WorkersOmitted != 3 || boardMap["workers_omitted"] != 3 {
		t.Fatalf("workers_omitted = %d map=%v, want 3", boardData.WorkersOmitted, boardMap["workers_omitted"])
	}
	legData := BuildWorkerLegInjectData(WorkerLegContext{LegID: "leg-1", AgentType: "implementer", ViewKind: "mounted"})
	if legMap := WorkerLegInjectToMap(legData); legMap["view_kind"] != "mounted" {
		t.Fatalf("leg view_kind = %v, want mounted", legMap["view_kind"])
	}
}
