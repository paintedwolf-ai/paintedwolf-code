package promptrender

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// The full sweep owns every state. This test delivers the answers of unmatched
// edits to one recipient of each role and set of tools.
func TestUnmatchedEditAnswersNameTheFile(t *testing.T) {
	stock, h, cells := writeFeedbackHarness(t)

	ctx := t.Context()
	refused := 0
	contractcheck.FailErr(t, "deliver refused edits", sweepUnmatchedEdits(ctx, h, cells, func(label string, cell oarproducers.AuthCell, obs oarproducers.DeliveredRefusalObservation, data map[string]any) {
		refused++
		if obs.Code != policycode.EditOldStringNotFound.String() || obs.HostActions == "" || !strings.Contains(obs.Body, data["path"].(string)) {
			t.Errorf("%s: the refusal does not name its file: %+v", label, obs)
		}
		if viols := EvaluateDeliveredRefusalForTest(stock, label, obs, cell.Auth, cell.Mode, cell.Posture, nil); len(viols) > 0 {
			t.Errorf("%s: %v", label, viols)
		}
	}))

	reported := 0
	err := h.RunLifecycleHookProducers(ctx, cells, func(out oarproducers.FiredOutcome) {
		_, name, ok := strings.Cut(out.EventLabel, policycode.EditDidNotMatch.String()+":")
		if !ok {
			return
		}
		reported++
		for _, state := range oarproducers.UnmatchedEditStates {
			if state.Name != name {
				continue
			}
			for _, path := range state.Paths() {
				if !strings.Contains(out.ActionCopy, path) {
					t.Errorf("%s (%s): no step for %s: %s", out.EventLabel, out.Cell.Label, path, out.ActionCopy)
				}
			}
		}
		if viols := checkClaimsOnce(stock, out.EventLabel, out.ActionCopy, out.Cell.Auth, out.Cell.Mode, out.Cell.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, false); len(viols) > 0 {
			t.Errorf("%s (%s): %v", out.EventLabel, out.Cell.Label, viols)
		}
	})
	contractcheck.FailErr(t, "raise reported edits", err)
	if want := len(cells) * len(oarproducers.UnmatchedEditStates); len(cells) == 0 || refused == 0 || reported != want {
		t.Fatalf("%d recipients: %d refusals and %d reports, want %d reports", len(cells), refused, reported, want)
	}
}

// writeFeedbackHarness returns the recipients that can change files.
func writeFeedbackHarness(t *testing.T) (*Stock, *oarproducers.Harness, []oarproducers.AuthCell) {
	t.Helper()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "load worker states", err)
	all, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "build authority cells", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build harness", err)
	return stock, h, writerCells(all, "command")
}

// The full sweep owns every state. This test delivers the answers about unread
// changes to one recipient of each role and set of tools.
func TestUnreadChangeAnswersNameTheFile(t *testing.T) {
	stock, h, cells := writeFeedbackHarness(t)
	ctx := t.Context()
	stopped := 0
	contractcheck.FailErr(t, "deliver stopped commands", sweepUnreadChanges(ctx, h, cells, func(label string, cell oarproducers.AuthCell, obs oarproducers.DeliveredRefusalObservation, data map[string]any) {
		stopped++
		if obs.Code != policycode.FileChangeNotRead.String() || !strings.Contains(obs.Body, data["path"].(string)) ||
			!strings.Contains(obs.Body, "\n"+data["change_text"].(string)) {
			t.Errorf("%s: the answer does not show the change: %+v", label, obs)
		}
		if viols := EvaluateDeliveredRefusalForTest(stock, label, obs, cell.Auth, cell.Mode, cell.Posture, nil); len(viols) > 0 {
			t.Errorf("%s: %v", label, viols)
		}
	}))
	reported := 0
	err := h.RunLifecycleHookProducers(ctx, cells, func(out oarproducers.FiredOutcome) {
		_, name, ok := strings.Cut(out.EventLabel, policycode.UnreadChangeReplaced.String()+":")
		if !ok {
			return
		}
		reported++
		for _, state := range oarproducers.UnreadChangeReports {
			if state.Name == name && !strings.Contains(out.ActionCopy, state.Path) {
				t.Errorf("%s (%s): no step for %s: %s", out.EventLabel, out.Cell.Label, state.Path, out.ActionCopy)
			}
		}
		if viols := checkClaimsOnce(stock, out.EventLabel, out.ActionCopy, out.Cell.Auth, out.Cell.Mode, out.Cell.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, false); len(viols) > 0 {
			t.Errorf("%s (%s): %v", out.EventLabel, out.Cell.Label, viols)
		}
	})
	contractcheck.FailErr(t, "raise reported changes", err)
	if want := len(cells) * len(oarproducers.UnreadChangeReports); len(cells) == 0 || stopped != len(cells)*len(oarproducers.UnreadChangeStops) || reported != want {
		t.Fatalf("%d recipients: %d stops and %d reports, want %d reports", len(cells), stopped, reported, want)
	}
}
