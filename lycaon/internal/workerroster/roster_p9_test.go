package workerroster_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRosterTracksEarlierUnresolvedCountAndPerResultOps(t *testing.T) {
	f := newFixture(t)
	w := f.worker(t, "builder", "implementer", "write")
	// Round 1: open changes.
	f.round(t, w, "job-1", true, "complete", "cp-1", api.WorkerStatusComplete)
	// Round 2: running (unsettled).
	f.round(t, w, "job-2", false, "", "", api.WorkerStatusRunning)

	roster, err := f.source.Build(t.Context(), "coord")
	testutil.FailErr(t, "build roster", err)
	row := rowByName(t, roster, "builder")
	if row.State != workerstate.Working {
		t.Fatalf("state = %s, want working", row.State)
	}
	if row.EarlierUnresolvedCount != 1 {
		t.Fatalf("EarlierUnresolvedCount = %d, want 1", row.EarlierUnresolvedCount)
	}
	if !slices.Contains(row.ResultOps, workerstate.OpPreview) || !slices.Contains(row.ResultOps, workerstate.OpPromote) {
		t.Fatalf("ResultOps = %v, want preview and promote", row.ResultOps)
	}
	if slices.Contains(row.ResultOps, workerstate.OpReject) || slices.Contains(row.ResultOps, workerstate.OpShelve) {
		t.Fatalf("ResultOps = %v, must not admit reject or shelve while working", row.ResultOps)
	}

	// Render turn-state orientation and verify P9 behavior:
	// - offers preview_overlay and promote_overlay
	// - does not offer reject_overlay or shelve_overlay
	// - shows count of earlier unresolved results and worker_history query
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.DeclaredReader(profiles, prompts.CoordinatorProfileID)
	testutil.FailErr(t, "DeclaredReader", err)
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testutil.ConfigRoot(t)}))
	block, err := inject.RenderTurnStateBlock(t.Context(), renderer, "coord", inject.TurnStateInjectInput{
		Reader:  reader,
		Workers: roster.Vars(),
	})
	testutil.FailErr(t, "RenderTurnStateBlock", err)
	for _, want := range []string{"`preview_overlay`", "`promote_overlay`", "worker_history(worker=\"builder\")", "1"} {
		if !strings.Contains(block, want) {
			t.Fatalf("turn-state missing %q:\n%s", want, block)
		}
	}
	for _, forbid := range []string{"`reject_overlay`", "`shelve_overlay`"} {
		if strings.Contains(block, forbid) {
			t.Fatalf("turn-state unexpectedly offered %s while working:\n%s", forbid, block)
		}
	}
}
