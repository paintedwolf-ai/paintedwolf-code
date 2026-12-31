package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/store"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubProgressSessionRepo struct {
	store.SessionRepository
	sessions map[string]*wire.Session
}

func (s stubProgressSessionRepo) Get(_ context.Context, id string) (*wire.Session, error) {
	sess, ok := s.sessions[id]
	if !ok {
		return nil, store.ErrSessionNotFound
	}
	return sess, nil
}

type stubAPIProgressStore struct {
	progress.Store
	snaps map[string]progress.Snapshot
	err   error
}

func (s stubAPIProgressStore) Snapshot(_ context.Context, sessionID string) (progress.Snapshot, error) {
	if s.err != nil {
		return progress.Snapshot{}, s.err
	}
	return s.snaps[sessionID], nil
}

func TestHandleSessionProgressReturnsDigestAndSurfacesStoreErrors(t *testing.T) {
	sessions := stubProgressSessionRepo{
		sessions: map[string]*wire.Session{
			"root-1":  {ID: "root-1"},
			"child-1": {ID: "child-1", ParentSessionID: "root-1", RootSessionID: "root-1"},
		},
	}

	callRoute := func(conv *Conversation, id string) *httptest.ResponseRecorder {
		r := chi.NewRouter()
		r.Get("/v1/sessions/{id}/progress", conv.handleSessionProgress)
		req := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+id+"/progress", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	rootSeeded := progress.NewSnapshot("run-root",
		progress.Row{ID: "p1", State: progress.ProgressStateDone, Label: "Seed schema"},
		progress.Row{ID: "p2", State: progress.ProgressStatePending, Label: "Run verification"},
	)
	childDecoy := progress.NewSnapshot("run-child",
		progress.Row{ID: "c1", State: progress.ProgressStateDone, Label: "Wrong child snapshot"},
	)
	rec := callRoute(&Conversation{
		sessionStore: sessions,
		progressStore: stubAPIProgressStore{snaps: map[string]progress.Snapshot{
			"root-1":  rootSeeded,
			"child-1": childDecoy,
		}},
		responses: &httpio.Responder{Logger: slog.Default()},
	}, "child-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var digest wire.ProgressDigest
	if err := json.Unmarshal(rec.Body.Bytes(), &digest); err != nil {
		t.Fatalf("decode digest: %v", err)
	}
	if len(digest.Steps) != 2 || digest.Steps[0].Label != "Seed schema" || digest.Steps[1].State != "pending" {
		t.Fatalf("unexpected digest steps: %+v", digest.Steps)
	}

	nilStoreRec := callRoute(&Conversation{
		sessionStore: sessions,
		responses:    &httpio.Responder{Logger: slog.Default()},
	}, "root-1")
	if nilStoreRec.Code != http.StatusOK {
		t.Fatalf("nil progressStore status = %d, want 200", nilStoreRec.Code)
	}
	var emptyDigest wire.ProgressDigest
	if err := json.Unmarshal(nilStoreRec.Body.Bytes(), &emptyDigest); err != nil {
		t.Fatalf("decode nil-store digest: %v", err)
	}
	if len(emptyDigest.Steps) != 0 {
		t.Fatalf("nil progressStore steps = %+v, want empty", emptyDigest.Steps)
	}

	failRec := callRoute(&Conversation{
		sessionStore:  sessions,
		progressStore: stubAPIProgressStore{err: errors.New("progress db locked")},
		responses:     &httpio.Responder{Logger: slog.Default()},
	}, "root-1")
	if failRec.Code != http.StatusInternalServerError {
		t.Fatalf("snapshot error status = %d, want 500", failRec.Code)
	}
}
