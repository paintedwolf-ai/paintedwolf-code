package progress_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVisibleStepsDropOptionalRows(t *testing.T) {
	rows := []progress.Row{
		{ID: "p1", State: progress.ProgressStatePending, Label: "first"},
		{ID: "p2", State: progress.ProgressStateDone, Label: "second"},
		{ID: "p3", State: progress.ProgressStateNA, Label: "third"},
		{ID: "p4", State: progress.ProgressStateOptional, Label: "synthesize report"},
	}
	steps := progress.VisibleSteps(rows)
	if len(steps) != 3 {
		t.Fatalf("items = %d want 3 (%+v)", len(steps), steps)
	}
	if steps[0].State != progress.ProgressStatePending || steps[0].Label != "first" {
		t.Fatalf("item0 = %+v", steps[0])
	}
	if steps[1].State != progress.ProgressStateDone || steps[2].State != progress.ProgressStateNA {
		t.Fatalf("states = %+v", steps)
	}
}

func TestProgressMissing(t *testing.T) {
	if !progress.ProgressMissing(nil) {
		t.Fatal("expected plan missing when rows are nil")
	}
	if progress.ProgressMissing([]progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "do the thing"}}) {
		t.Fatal("expected plan present with a row")
	}
}

func TestVisibleStepsClampOverlongLabels(t *testing.T) {
	long := strings.Repeat("b", progress.MaxLabelRunes+10)
	steps := progress.VisibleSteps([]progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: long}})
	if len(steps) != 1 {
		t.Fatalf("items = %d want 1", len(steps))
	}
	if n := len([]rune(steps[0].Label)); n > progress.MaxLabelRunes+1 {
		t.Fatalf("label not clamped: %d runes", n)
	}
}

func TestSummarizeUpdateCountsCurrentStates(t *testing.T) {
	steps := progress.VisibleSteps([]progress.Row{
		{ID: "p1", State: progress.ProgressStatePending, Label: "a"},
		{ID: "p2", State: progress.ProgressStateDone, Label: "b"},
		{ID: "p3", State: progress.ProgressStateNA, Label: "c"},
	})
	got := progress.SummarizeUpdate(steps, 17)
	if got.ChangeCount != 17 || got.TotalSteps != 3 || got.Pending != 1 || got.Done != 1 || got.NA != 1 {
		t.Fatalf("SummarizeUpdate = %+v", got)
	}
}

func TestAllTerminalAndOpenSteps(t *testing.T) {
	if progress.HasOpenSteps(nil) || progress.AllTerminal(nil) {
		t.Fatal("empty rows must have no open steps and not be terminal")
	}
	doneAndNA := []progress.Row{
		{ID: "p1", State: progress.ProgressStateDone, Label: "a"},
		{ID: "p2", State: progress.ProgressStateNA, Label: "b"},
		{ID: "p3", State: progress.ProgressStateOptional, Label: "opt"},
	}
	if !progress.AllTerminal(doneAndNA) || progress.HasOpenSteps(doneAndNA) {
		t.Fatal("done + na + optional should be terminal with zero open steps")
	}
	withOpen := slices.Concat(doneAndNA[:2], []progress.Row{{ID: "p3", State: progress.ProgressStatePending, Label: "c"}})
	if progress.AllTerminal(withOpen) || !progress.HasOpenSteps(withOpen) || progress.OpenStepCount(withOpen) != 1 {
		t.Fatal("pending row must block completion and count as 1 open step")
	}
	if got := progress.Summarize(withOpen); got.Completed != 1 || got.Pending != 1 || got.NotPursued != 1 {
		t.Fatalf("summary = %+v, want one completed, one pending and one not pursued", got)
	}
}

func TestRenderMarkdownAndBuildDigest(t *testing.T) {
	s := progresstest.New(t, "root-1")
	out, err := s.Apply(t.Context(), "root-1", progresstest.Edit{
		Replace: []progresstest.Item{
			{Label: "a", State: progress.ProgressStatePending},
			{Label: "b", State: progress.ProgressStateOptional},
		},
	}, progresstest.Turn{})
	testutil.FailErr(t, "apply initial rows", err)
	if out.Snapshot.RenderMarkdown() != "- [ ] a\n- [>] b" {
		t.Fatalf("RenderMarkdown = %q", out.Snapshot.RenderMarkdown())
	}
	digest := progress.BuildDigest(out.Snapshot)
	if digest.Revision != out.Snapshot.DocumentVersion() || len(digest.Steps) != 1 || digest.Steps[0].Label != "a" {
		t.Fatalf("BuildDigest = %+v", digest)
	}
	other, err := s.Snapshot(t.Context(), "other")
	testutil.FailErr(t, "snapshot unset session", err)
	if !other.Missing() || progress.BuildDigest(other).Revision != 0 {
		t.Fatalf("unset snapshot = %+v", other)
	}
}

func TestInitialProgressItemStates(t *testing.T) {
	predicateCases := []struct {
		state string
		want  bool
	}{
		{state: "pending", want: true},
		{state: "optional", want: true},
		{state: "done", want: false},
		{state: "na", want: false},
		{state: "", want: false},
		{state: "unknown", want: false},
	}
	for _, tc := range predicateCases {
		if got := progress.IsInitialProgressItemState(tc.state); got != tc.want {
			t.Fatalf("IsInitialProgressItemState(%q) = %t, want %t", tc.state, got, tc.want)
		}
	}
}
