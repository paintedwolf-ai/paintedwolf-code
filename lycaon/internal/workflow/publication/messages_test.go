package publication

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type publicationSessions struct {
	rows      []api.Message
	outboxed  bool
	sessionID string
	notice    api.WorkerResultRef
	reject    error
}

func (s *publicationSessions) Get(context.Context, string) (*api.Session, error) {
	return &api.Session{ProjectID: "project"}, nil
}
func (s *publicationSessions) AppendMessages(_ context.Context, _ string, msgs ...api.Message) error {
	s.rows = append(s.rows, msgs...)
	return nil
}
func (s *publicationSessions) AppendMessagesWith(_ context.Context, _ string, mutate func(*sql.Tx) ([]api.Message, error)) error {
	rows, err := mutate(nil)
	if err != nil {
		return err
	}
	s.rows = append(s.rows, rows...)
	return nil
}
func (s *publicationSessions) AppendWorkerNotice(_ context.Context, id string, msg api.Message, ref api.WorkerResultRef) (api.Message, error) {
	s.sessionID, s.notice = id, ref
	if s.reject != nil {
		return api.Message{}, s.reject
	}
	msg.Seq = int64(len(s.rows) + 1)
	s.rows = append(s.rows, msg)
	return msg, nil
}
func (s *publicationSessions) MessageEventsOutboxed() bool { return s.outboxed }

type publicationRuns struct {
	runstate.RunsRepository
	active *api.WorkflowRun
	err    error
}

func (r publicationRuns) ActiveBySession(_ context.Context, id string) (*api.WorkflowRun, error) {
	if r.active != nil && r.active.SessionID != id {
		return nil, nil
	}
	return r.active, r.err
}

func TestWorkflowStampPreservesExplicitRunAndBoundaryMessages(t *testing.T) {
	sessions := &publicationSessions{outboxed: true}
	publisher := &Messages{
		SessionStore:    sessions,
		TranscriptStore: sessions,
		Runs:            publicationRuns{active: &api.WorkflowRun{ID: "active", SessionID: "session"}},
		Events:          &events.Publisher{Hub: events.NewMemoryHub()},
	}
	err := publisher.StampAndAppendMessages(t.Context(), "session", api.Message{ID: "ordinary"}, api.Message{ID: "explicit", WorkflowRunID: "previous"}, api.Message{ID: "boundary", Kind: api.MessageKindWorkflowBoundary})
	if err != nil {
		t.Fatalf("operation failed: %v", err)
	}
	if len(sessions.rows) != 3 || sessions.rows[0].WorkflowRunID != "active" || sessions.rows[1].WorkflowRunID != "previous" || sessions.rows[2].WorkflowRunID != "" {
		t.Fatalf("stamped messages=%+v", sessions.rows)
	}
	settled := false
	err = publisher.StampAndAppendSettledResult(t.Context(), "session", []api.Message{{ID: "result"}}, func(*sql.Tx) error {
		settled = true
		return nil
	})
	if err != nil || !settled || len(sessions.rows) != 4 || sessions.rows[3].WorkflowRunID != "active" {
		t.Fatalf("settled result: settled=%v rows=%+v err=%v", settled, sessions.rows, err)
	}
	if err := publisher.Append(t.Context(), "session", api.Message{ID: "appended"}); err != nil {
		t.Fatalf("append failed: %v", err)
	}
	publisher.PublishPatch(t.Context(), "session", api.Message{ID: "appended"})
	sessions.outboxed = false
	if err := publisher.Append(t.Context(), "session", api.Message{ID: "live"}); err != nil {
		t.Fatalf("live append failed: %v", err)
	}
	publisher.PublishPatch(t.Context(), "session", api.Message{ID: "live"})
	if err := (&Messages{}).Append(t.Context(), "session", api.Message{ID: "missing"}); err == nil {
		t.Fatal("expected unconfigured store error on Append")
	}
	if err := (&Messages{}).StampAndAppendMessages(t.Context(), "session", api.Message{ID: "missing"}); err == nil {
		t.Fatal("expected unconfigured store error on StampAndAppendMessages")
	}
}

func TestWorkerNoticeBindsResultToCommittedWorkflowRow(t *testing.T) {
	t.Parallel()
	active := &api.WorkflowRun{ID: "current", SessionID: "parent"}
	ref := api.WorkerResultRef{JobID: "job", ResultID: "result", Attempt: 2}
	for _, tc := range []struct {
		session, explicit, want string
	}{
		{active.SessionID, "", active.ID},
		{active.SessionID, "previous", "previous"},
		{"other", "", ""},
	} {
		store := &publicationSessions{}
		pub := &Messages{SessionStore: store, TranscriptStore: store, Runs: publicationRuns{active: active}}
		msg := api.Message{ID: "notice", WorkflowRunID: tc.explicit}
		saved, err := pub.StampAndAppendWorkerNotice(t.Context(), tc.session, msg, ref)
		if err != nil || store.sessionID != tc.session || store.notice != ref || len(store.rows) != 1 {
			t.Fatalf("notice binding for %+v: store=%+v err=%v", tc, store, err)
		}
		row := store.rows[0]
		if row.ID != msg.ID || row.WorkflowRunID != tc.want || saved.ID != row.ID ||
			saved.WorkflowRunID != row.WorkflowRunID || saved.Seq == 0 || saved.Seq != row.Seq {
			t.Fatalf("notice for %+v: committed=%+v returned=%+v", tc, row, saved)
		}
	}
}

func TestWorkflowAdmissionFailuresDoNotPublishUnboundRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := &publicationSessions{}
	lookup := errors.New("workflow read failed")
	pub := &Messages{SessionStore: store, TranscriptStore: store, Runs: publicationRuns{err: lookup}}
	msg := api.Message{ID: "notice"}
	ref := api.WorkerResultRef{JobID: "job", ResultID: "result", Attempt: 1}
	if err := pub.StampAndAppendMessages(ctx, "parent", msg); !errors.Is(err, lookup) {
		t.Fatalf("batch lookup: %v", err)
	}
	if _, err := pub.StampAndAppendWorkerNotice(ctx, "parent", msg, ref); !errors.Is(err, lookup) {
		t.Fatalf("notice lookup: %v", err)
	}
	if err := pub.StampAndAppendSettledResult(ctx, "parent", []api.Message{msg}, func(*sql.Tx) error { return nil }); !errors.Is(err, lookup) {
		t.Fatalf("result lookup: %v", err)
	}
	if len(store.rows) != 0 || store.sessionID != "" {
		t.Fatalf("failed lookup reached transcript: %+v", store)
	}

	pub.Runs = publicationRuns{}
	refusal := errors.New("the ledger refuses")
	if err := pub.StampAndAppendSettledResult(ctx, "parent", []api.Message{msg}, func(*sql.Tx) error { return refusal }); !errors.Is(err, refusal) || len(store.rows) != 0 {
		t.Fatalf("refused settlement stored %+v: %v", store.rows, err)
	}
	store.reject = errors.New("notice no longer pending")
	saved, err := pub.StampAndAppendWorkerNotice(ctx, "parent", msg, ref)
	if !errors.Is(err, store.reject) || saved.ID != "" || len(store.rows) != 0 || store.notice != ref {
		t.Fatalf("rejected result escaped transaction: store=%+v saved=%+v err=%v", store, saved, err)
	}
}
