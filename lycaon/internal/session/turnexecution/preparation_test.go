package turnexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/preparation"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOpeningPreparationFailureReleasesResident(t *testing.T) {
	released := false
	ctx := modelcall.WithResidentPreparation(t.Context(), func() { released = true })
	service := Service{Preparation: &preparation.Service{}}
	_, err := service.executePromptRun(ctx, &api.Session{ID: "s"}, "s", promptinput.Input{TurnKind: promptinput.TurnUser}, store.TurnExecution{}, "", "", false, func() {})
	if err == nil || !released {
		t.Fatalf("opening history failure: err=%v released=%t", err, released)
	}
}
