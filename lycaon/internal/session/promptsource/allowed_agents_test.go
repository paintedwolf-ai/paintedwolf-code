package promptsource

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingTranscript struct{ reads int }

func (c *countingTranscript) GetMessages(context.Context, string) ([]api.Message, error) {
	c.reads++
	return nil, nil
}

type stubFrame struct {
	agents []string
	err    error
}

func (s stubFrame) BuildCoordinatorTurnFrame(context.Context, string, *api.Session) (inject.CoordinatorTurnFrame, error) {
	if s.err != nil {
		return inject.CoordinatorTurnFrame{}, s.err
	}
	return inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{AllowedAgents: append([]string(nil), s.agents...)},
	}, nil
}

func TestAllowedAgentsResolvesWithoutStateReading(t *testing.T) {
	transcript := &countingTranscript{}
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{TranscriptStore: transcript})
	sess := &api.Session{ID: "sess-1"}

	if got, err := (*Context)(nil).AllowedAgents(t.Context(), sess); err != nil || got != nil {
		t.Fatalf("nil context: got (%v, %v), want (nil, nil)", got, err)
	}
	ctxSrc := &Context{WorkerState: state}
	if got, err := ctxSrc.AllowedAgents(t.Context(), sess); err != nil || got != nil {
		t.Fatalf("nil frame: got (%v, %v), want (nil, nil)", got, err)
	}

	wantErr := errors.New("frame unavailable")
	ctxSrc.Frame = stubFrame{err: wantErr}
	if _, err := ctxSrc.AllowedAgents(t.Context(), sess); !errors.Is(err, wantErr) {
		t.Fatalf("frame error: got %v, want %v", err, wantErr)
	}

	ctxSrc.Frame = stubFrame{agents: []string{"implementer", "skeptic"}}
	got, err := ctxSrc.AllowedAgents(t.Context(), sess)
	if err != nil {
		t.Fatalf("AllowedAgents: %v", err)
	}
	if !slices.Equal(got, []string{"implementer", "skeptic"}) {
		t.Fatalf("AllowedAgents = %v, want [implementer skeptic]", got)
	}
	if transcript.reads != 0 {
		t.Fatalf("AllowedAgents triggered %d state transcript reads, want 0", transcript.reads)
	}
}
