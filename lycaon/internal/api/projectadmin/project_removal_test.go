package projectadmin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHandleCancelProjectRemovalAnswersAccepted(t *testing.T) {
	registry := projecttest.NewRegistry(t)
	created, err := registry.Create(t.Context(), project.CreateParams{
		Roots: []project.AttachRootParams{{Path: t.TempDir(), Label: "Work"}},
	})
	testutil.FailErr(t, "create project", err)

	entered, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	owner := &projectremoval.Owner{
		Projects: registry,
		Store:    projectremoval.NewStore(testdbfixture.Open(t, "project-removal-cancel.db")),
		Run: func(ctx context.Context, work func(context.Context)) {
			go func() { defer close(done); work(context.WithoutCancel(ctx)) }()
		},
		Delete: func(ctx context.Context, _ string, _ bool, _ string, _ func(wire.ProjectRemovalProgress)) error {
			gate := projectremoval.CancelGateFromContext(ctx)
			close(entered)
			<-ctx.Done()
			<-finish
			if gate.IsUserCanceled(ctx) {
				return &projectremoval.Failure{Code: wire.ApiErrorCodeProjectRemovalCanceled, Message: gate.CanceledMessage()}
			}
			return ctx.Err()
		},
	}

	opID := uuid.NewString()
	_, err = owner.Remove(t.Context(), created.ID, wire.ProjectRemovalRequest{OperationID: opID})
	testutil.FailErr(t, "accept removal", err)
	<-entered

	removal := &Removal{
		Owner:     owner,
		responses: &httpio.Responder{},
	}
	router := chi.NewRouter()
	router.Delete("/v1/projects/{id}/removals/{operation_id}", removal.HandleCancelProjectRemoval)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/projects/"+created.ID+"/removals/"+opID, nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	close(finish)
	<-done

	if rec.Code != http.StatusAccepted {
		t.Fatalf("DELETE cancelProjectRemoval status = %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
	var got wire.ProjectRemovalResult
	testutil.FailErr(t, "decode cancelProjectRemoval response", json.Unmarshal(rec.Body.Bytes(), &got))
	if got.OperationID != opID || got.ProjectID != created.ID || got.Progress == nil {
		t.Fatalf("cancelProjectRemoval body = %+v, want active operation %s for project %s", got, opID, created.ID)
	}
}
