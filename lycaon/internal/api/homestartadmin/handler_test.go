package homestartadmin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/homestart"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHomeStartRejectsInvalidChoicesAndPromptReplacement(t *testing.T) {
	h := &Handler{responses: &httpio.Responder{}}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		body    string
	}{
		{"invalid Home focus", h.HandlePrepare, `{"mode":"invalid"}`},
		{"missing choices", h.HandlePut, "{}"},
		{"unknown mode", h.HandlePut, `{"choices":{"mode":"invalid"}}`},
		{"unpaired provider", h.HandlePut, `{"choices":{"provider_id":"fixture"}}`},
		{"unpaired model", h.HandlePut, `{"choices":{"model":"fixture"}}`},
		{"missing revision", h.HandleReissueFirstPrompt, "{}"},
		{"invalid operation", h.HandleReissueFirstPrompt, `{"expected_revision":1,"operation_id":"invalid"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(people.WithCaller(t.Context(), people.Person{ID: uuid.NewString(), Role: wire.PersonRoleOwner}),
				http.MethodPost, "/v1/home-starts/fixture", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			tc.handler(res, req)
			assertHomeStartError(t, res, http.StatusBadRequest, wire.ApiErrorCodeInvalidRequest)
		})
	}
}

func TestHomeStartRejectsUnauthenticatedAccess(t *testing.T) {
	h := &Handler{responses: &httpio.Responder{}}
	for _, handler := range []http.HandlerFunc{
		h.HandlePrepare, h.HandleGetCapabilities, h.HandleGet, h.HandlePut, h.HandleStop, h.HandleReissueFirstPrompt,
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/home-starts/fixture", nil)
		res := httptest.NewRecorder()
		handler(res, req)
		assertHomeStartError(t, res, http.StatusForbidden, wire.ApiErrorCodeForbidden)
	}
}

func TestHomeStartRejectsAConflictingReplacementReplay(t *testing.T) {
	fixture := storetest.New(t)
	starts := homestart.NewStore(fixture.DB())
	person, err := fixture.People.HostOwner(t.Context())
	testutil.FailErr(t, "load authenticated person", err)
	launchID := uuid.NewString()
	rec, err := starts.Reserve(t.Context(), launchID, person.ID, wire.HomeStartChoices{})
	testutil.FailErr(t, "reserve launch", err)

	h := &Handler{deps: Deps{Store: starts, FirstTurns: noFirstTurns{}}, responses: &httpio.Responder{}}
	router := chi.NewRouter()
	router.Post("/v1/home-starts/{launch_id}/reissue-first-prompt", h.HandleReissueFirstPrompt)
	path := "/v1/home-starts/" + launchID + "/reissue-first-prompt"
	replace := func(replacement string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(wire.ReissueHomeStartFirstPromptRequest{
			ExpectedRevision: rec.Revision, OperationID: rec.PromptOperationID, ReplacementOperationID: replacement,
		})
		testutil.FailErr(t, "encode replacement", err)
		req := httptest.NewRequestWithContext(people.WithCaller(t.Context(), person),
			http.MethodPost, path, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	replacement := uuid.NewString()
	accepted := replace(replacement)
	var updated wire.HomeStart
	testutil.FailErr(t, "decode accepted replacement", json.Unmarshal(accepted.Body.Bytes(), &updated))
	if accepted.Code != http.StatusOK || updated.FirstPrompt.OperationID != replacement {
		t.Fatalf("replacement returned %d with prompt %+v", accepted.Code, updated.FirstPrompt)
	}
	conflict := replace(uuid.NewString())
	assertHomeStartError(t, conflict, http.StatusConflict, wire.ApiErrorCodeIdempotencyConflict)

	stored, err := starts.Get(t.Context(), launchID, person.ID)
	testutil.FailErr(t, "load reserved launch after conflicting replay", err)
	if stored.PromptOperationID != replacement || stored.Revision != updated.Revision {
		t.Fatalf("conflicting replay changed first prompt to %s at revision %d", stored.PromptOperationID, stored.Revision)
	}
}

func assertHomeStartError(t *testing.T, res *httptest.ResponseRecorder, status int, code wire.ApiErrorCode) {
	t.Helper()
	var errorBody wire.ErrorResponse
	testutil.FailErr(t, "decode home start error", json.Unmarshal(res.Body.Bytes(), &errorBody))
	if res.Code != status || errorBody.Code != code {
		t.Fatalf("home start returned %d/%s, want %d/%s", res.Code, errorBody.Code, status, code)
	}
}
