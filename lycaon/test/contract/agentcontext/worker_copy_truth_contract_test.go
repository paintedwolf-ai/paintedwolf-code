package contract

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestWorkerCopyInterpolationSensitivity(t *testing.T) {
	engine := contractcheck.BundledPromptEngineForRoot(t)
	renderer := prompts.NewInjectRenderer(engine)

	coordReader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
	contractcheck.FailErr(t, "DeclaredReader coordinator", err)
	b1, err := inject.RenderTurnStateBlock(context.Background(), renderer, "s1", inject.TurnStateInjectInput{
		Reader:  coordReader,
		Workers: []map[string]any{{"name": "worker-one", "agent": "implementer", "state": "delivered", "parked_reason": "process_done", "result_handle": "res-one", "result_disposition": "shelved", "shelve_reason": "defer-alpha"}},
	})
	contractcheck.FailErr(t, "turn state 1", err)
	b2, err := inject.RenderTurnStateBlock(context.Background(), renderer, "s2", inject.TurnStateInjectInput{
		Reader:  coordReader,
		Workers: []map[string]any{{"name": "worker-two", "agent": "implementer", "state": "delivered", "parked_reason": "timer_elapsed", "result_handle": "res-two", "result_disposition": "shelved", "shelve_reason": "defer-beta"}},
	})
	contractcheck.FailErr(t, "turn state 2", err)
	if b1 == b2 || !strings.Contains(b1, "worker-one") || !strings.Contains(b1, "res-one") || !strings.Contains(b1, "process_done") || !strings.Contains(b1, "defer-alpha") || strings.Contains(b1, "worker-two") || strings.Contains(b1, "res-two") || strings.Contains(b1, "defer-beta") {
		t.Fatalf("turn-state interpolation failed:\nb1=%s\nb2=%s", b1, b2)
	}

	m1, err := inject.RenderCoordinatorMessageStatus(context.Background(), renderer, prompts.Reader{}, "s1", inject.CoordinatorMessageStatus{UnreadMessages: 11, UnreadWorkers: 2, AwaitingReply: []string{"scout-alpha"}})
	contractcheck.FailErr(t, "message status 1", err)
	m2, err := inject.RenderCoordinatorMessageStatus(context.Background(), renderer, prompts.Reader{}, "s2", inject.CoordinatorMessageStatus{UnreadMessages: 22, UnreadWorkers: 3, AwaitingReply: []string{"scout-beta"}})
	contractcheck.FailErr(t, "message status 2", err)
	if m1 == m2 || !strings.Contains(m1, "scout-alpha") || !strings.Contains(m1, "11") || strings.Contains(m1, "scout-beta") || strings.Contains(m1, "22") {
		t.Fatalf("worker-messages interpolation failed:\nm1=%s\nm2=%s", m1, m2)
	}

	r1, err := inject.RenderWorkerRoundBlock(context.Background(), renderer, "c1", inject.WorkerRoundFrame{
		Ordinal: 2, Charter: api.WorkerTaskCharter{Goal: "brief-one"}, Workspace: "refreshed", EarlierResults: []string{"res-old-1"},
	})
	contractcheck.FailErr(t, "RenderWorkerRoundBlock r1", err)
	r2, err := inject.RenderWorkerRoundBlock(context.Background(), renderer, "c2", inject.WorkerRoundFrame{
		Ordinal: 5, Charter: api.WorkerTaskCharter{Goal: "brief-two"}, Workspace: "reset", EarlierResults: []string{"res-old-9"},
	})
	contractcheck.FailErr(t, "RenderWorkerRoundBlock r2", err)
	if r1.Header == r2.Header || !strings.Contains(r1.Header, "res-old-1") || strings.Contains(r1.Header, "res-old-9") {
		t.Fatalf("worker-round interpolation failed:\nr1=%+v\nr2=%+v", r1, r2)
	}
}
