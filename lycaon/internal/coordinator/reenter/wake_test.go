package reenter_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/reenter"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

type recordedNudge struct {
	sessionID string
	wake      anchor.ID
	inform    anchor.ID
	legID     string
}

type recordingNudger struct {
	nudges      []recordedNudge
	legFinished int
}

func (r *recordingNudger) Nudge(_ context.Context, sessionID string, wake, inform anchor.ID, legID string, _ anchor.Envelope) *actionoutcome.Ticket {
	r.nudges = append(r.nudges, recordedNudge{
		sessionID: sessionID,
		wake:      wake,
		inform:    inform,
		legID:     legID,
	})
	if wake == anchor.LegFinished {
		r.legFinished++
	}
	return nil
}

func TestNudgeOnManifestReenterSkipsWorkerTaskFinishedInject(t *testing.T) {
	n := &recordingNudger{}
	manifest := workflowdef.Manifest{PhaseDefs: []workflowdef.PhaseDef{{
		ID: "work",
		OnReenter: workflowdef.PhaseOnReenter{
			InjectKick: anchor.InformRender(anchor.WorkerTaskFinished),
			ReenterLeg: "implement-work:{session_id}",
		},
	}}}
	reenter.NudgeOnManifestReenter(context.Background(), n, "sess-1", manifest, "work", "work")
	if len(n.nudges) != 0 || n.legFinished != 0 {
		t.Fatalf("nudges = %+v want none (bridge triggers worker wake)", n.nudges)
	}
}

func TestNudgeOnManifestReenterLegFinished(t *testing.T) {
	n := &recordingNudger{}
	manifest := workflowdef.Manifest{PhaseDefs: []workflowdef.PhaseDef{{
		ID:        "work",
		OnReenter: workflowdef.PhaseOnReenter{ReenterLeg: "leg:{session_id}"},
	}}}
	reenter.NudgeOnManifestReenter(context.Background(), n, "sess-1", manifest, "work", "work")
	if len(n.nudges) != 1 {
		t.Fatalf("nudges = %+v want 1", n.nudges)
	}
	got := n.nudges[0]
	if got.sessionID != "sess-1" || got.wake != anchor.LegFinished || got.inform != anchor.LegFinished || got.legID != "leg:sess-1" {
		t.Fatalf("nudge = %+v, want session=sess-1 wake=%s inform=%s legID=leg:sess-1", got, anchor.LegFinished, anchor.LegFinished)
	}
}
