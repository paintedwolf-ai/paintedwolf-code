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

	m1, err := inject.RenderWorkerMessagesBlock(context.Background(), renderer, coordReader, "s1", "coordinator", []inject.WorkerMessageLine{
		{Worker: "scout-alpha", Seq: 11, NeedsReply: true, Body: "payload-alpha"},
	}, false, 0)
	contractcheck.FailErr(t, "render the first messages", err)
	m2, err := inject.RenderWorkerMessagesBlock(context.Background(), renderer, coordReader, "s2", "coordinator", []inject.WorkerMessageLine{
		{Worker: "scout-beta", Seq: 22, NeedsReply: true, Body: "payload-beta"},
		{Worker: "scout-beta", Seq: 23, Body: "second-beta"},
	}, true, 0)
	contractcheck.FailErr(t, "render the second messages", err)
	if m1.Header == m2.Header || m1.Messages == m2.Messages || !strings.Contains(m1.Messages, "scout-alpha") || strings.Contains(m1.Messages, "scout-beta") {
		t.Fatalf("worker-messages interpolation failed:\nm1=%+v\nm2=%+v", m1, m2)
	}

	r1, err := inject.RenderWorkerRoundBlock(context.Background(), renderer, "c1", inject.WorkerRoundFrame{
		Ordinal: 2, Charter: api.WorkerTaskCharter{Goal: "brief-one"}, Workspace: "refreshed", EarlierResults: []string{"res-old-1"},
		Instructions: []inject.WorkerMessageLine{{Worker: "coordinator", Seq: 1, Body: "latest"}},
	})
	contractcheck.FailErr(t, "RenderWorkerRoundBlock r1", err)
	r2, err := inject.RenderWorkerRoundBlock(context.Background(), renderer, "c2", inject.WorkerRoundFrame{
		Ordinal: 5, Charter: api.WorkerTaskCharter{Goal: "brief-two"}, Workspace: "reset", EarlierResults: []string{"res-old-9"},
		Instructions:        []inject.WorkerMessageLine{{Worker: "coordinator", Seq: 1, Body: "latest"}},
		InstructionsOmitted: 2,
	})
	contractcheck.FailErr(t, "RenderWorkerRoundBlock r2", err)
	if r1.Header == r2.Header || !strings.Contains(r1.Header, "res-old-1") || strings.Contains(r1.Header, "res-old-9") {
		t.Fatalf("worker-round interpolation failed:\nr1=%+v\nr2=%+v", r1, r2)
	}
	if strings.Contains(r1.Header, "omitted") || strings.Contains(r1.Messages, "omitted") {
		t.Fatalf("zero omitted instructions must not mention omission:\nr1=%+v", r1)
	}
	if !strings.Contains(r2.Header, "2 earlier instructions were omitted") || strings.Contains(r2.Messages, "omitted") {
		t.Fatalf("omitted instructions note must render in host header, not coordinator messages:\nr2=%+v", r2)
	}
}
