package editoradmin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type failingPublishHub struct {
	events.ReplayHub
	err error
}

func (h failingPublishHub) Publish(context.Context, wire.EventTopic, events.PublishKey, any) error {
	return h.err
}

func waitForEditorDocumentEvent(
	t *testing.T,
	updates <-chan wire.EventEnvelope,
	documentID string,
	match func(wire.EventEnvelope, wire.EditorDocumentEvent) bool,
) (wire.EventEnvelope, wire.EditorDocumentEvent) {
	t.Helper()
	for {
		select {
		case env := <-updates:
			if env.Topic != wire.EventTopicEditorDocument {
				continue
			}
			var ev wire.EditorDocumentEvent
			testutil.FailErr(t, "decode editor_document event", json.Unmarshal(env.Data, &ev))
			if ev.ID != documentID {
				continue
			}
			if match == nil || match(env, ev) {
				return env, ev
			}
		case <-t.Context().Done():
			t.Fatalf("timed out waiting for editor_document event for %s", documentID)
		}
	}
}

func TestPublishEditorDocumentContinuesAfterRequestCanceledOnSave(t *testing.T) {
	f := newEditorFixture(t)
	opened := f.open(t, "a.txt", "window")
	updated := f.replace(t, opened, "beta\n")

	updates, unsubscribe, err := f.h.Events.Subscribe(t.Context(), events.Subscription{
		Project: f.project.ID,
		Viewer:  f.owner,
	})
	testutil.FailErr(t, "subscribe to editor events", err)
	defer unsubscribe()

	reqCtx, cancelReq := context.WithCancel(people.WithCaller(t.Context(), f.owner))
	defer cancelReq()
	f.h.EditorDocuments.SetOnChange(func(ctx context.Context, change editordoc.Change) {
		cancelReq()
		f.h.PublishEditorDocumentChange(ctx, change)
	})

	body, err := json.Marshal(wire.SaveEditorDocumentRequest{
		OperationID:      uuid.NewString(),
		ClientID:         "window",
		ExpectedRevision: updated.Revision,
	})
	testutil.FailErr(t, "encode save request", err)
	req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, f.documentPath(opened.ID, "/save"), bytes.NewReader(body))
	req.Header.Set("Content-Type", httpio.MediaTypeJSON)
	res := httptest.NewRecorder()
	f.router.ServeHTTP(res, req)

	saved := decodeStatus[wire.EditorDocument](t, "save document", res, http.StatusOK)
	if !errors.Is(reqCtx.Err(), context.Canceled) {
		t.Fatalf("request context error = %v, want %v", reqCtx.Err(), context.Canceled)
	}
	if got := f.disk(t, "a.txt"); got != "beta\n" {
		t.Fatalf("saved file content = %q, want %q", got, "beta\n")
	}

	env, ev := waitForEditorDocumentEvent(t, updates, opened.ID, func(_ wire.EventEnvelope, ev wire.EditorDocumentEvent) bool {
		return !ev.Dirty && ev.Revision == saved.Revision
	})
	if env.EntityRevision != uint64(saved.Revision) {
		t.Fatalf("envelope entity_revision = %d, want %d", env.EntityRevision, saved.Revision)
	}
	if ev.Dirty {
		t.Fatal("published event after save still marked document dirty")
	}
}

func TestPublishEditorDocumentChangeReportsReadFailureAndPublishesFallback(t *testing.T) {
	var logged syncBuffer
	f := newEditorFixture(t, withLogger(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))))

	updates, unsubscribe, err := f.h.Events.Subscribe(t.Context(), events.Subscription{
		Project: f.project.ID,
		Viewer:  f.owner,
	})
	testutil.FailErr(t, "subscribe to editor events", err)
	defer unsubscribe()

	fallback := &editordoc.Document{
		ID:        uuid.NewString(),
		ProjectID: f.project.ID,
		Path:      "missing.txt",
		Encoding:  "utf-8",
		Revision:  3,
		Dirty:     true,
	}
	f.h.PublishEditorDocumentChange(t.Context(), editordoc.Change{
		Document:       fallback,
		ContentChanged: true,
	})

	if got := logged.String(); !strings.Contains(got, "read current snapshot failed") || !strings.Contains(got, editordoc.ErrNotFound.Error()) {
		t.Fatalf("warning log = %q, want snapshot read failure and error", got)
	}

	env, ev := waitForEditorDocumentEvent(t, updates, fallback.ID, nil)
	if env.EntityRevision != uint64(fallback.Revision) {
		t.Fatalf("envelope entity_revision = %d, want %d", env.EntityRevision, fallback.Revision)
	}
	if ev.Revision != fallback.Revision || !ev.ContentChanged || !ev.Dirty {
		t.Fatalf("published fallback event = %+v, want revision %d dirty content_changed", ev, fallback.Revision)
	}
}

func TestPublishEditorDocumentReportsReadAndHubFailures(t *testing.T) {
	t.Run("missing snapshot without fallback logs failure", func(t *testing.T) {
		var logged syncBuffer
		f := newEditorFixture(t, withLogger(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))))

		f.h.PublishEditorDocument(t.Context(), f.project.ID, uuid.NewString(), false)
		f.h.PublishEditorDocumentChange(t.Context(), editordoc.Change{})

		if got := logged.String(); !strings.Contains(got, "read current snapshot failed") || !strings.Contains(got, editordoc.ErrNotFound.Error()) {
			t.Fatalf("warning log = %q, want snapshot read failure and error", got)
		}
	})

	t.Run("hub publish error logs failure", func(t *testing.T) {
		var logged syncBuffer
		cause := errors.New("hub unavailable")
		f := newEditorFixture(t,
			withLogger(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))),
			withEventHubWrapper(func(base events.ReplayHub) events.ReplayHub {
				return failingPublishHub{ReplayHub: base, err: cause}
			}),
		)
		opened := f.open(t, "a.txt", "window")

		f.h.PublishEditorDocument(t.Context(), f.project.ID, opened.ID, false)

		if got := logged.String(); !strings.Contains(got, "event publish failed") || !strings.Contains(got, cause.Error()) {
			t.Fatalf("warning log = %q, want event publish failure and cause", got)
		}
	})
}
