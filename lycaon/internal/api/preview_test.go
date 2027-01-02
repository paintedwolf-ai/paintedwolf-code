package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/browser/preview"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHandleWatchPreviewRequiresExplicitWatchingBoolean(t *testing.T) {
	ctrl := preview.NewController(preview.DefaultConfig(), nil)
	srv := newTestServer(t, func(d *Dependencies) {
		d.Host.Preview = ctrl
	})

	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, t.TempDir())
	testutil.FailErr(t, "create project", err)
	created, err := srv.Routes.Conversation.sessionStore.Create(t.Context(), wire.CreateSessionRequest{}, p.ID)
	testutil.FailErr(t, "create session", err)

	postWatch := func(rawBody string) *httptest.ResponseRecorder {
		req := newAuthedRequest(http.MethodPost, "/v1/sessions/"+created.ID+"/previews/watch", bytes.NewBufferString(rawBody))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Start an active watch for page-1.
	startRec := postWatch(`{"page_id":"page-1","watching":true}`)
	if startRec.Code != http.StatusOK {
		t.Fatalf("start watch status = %d, want 200 (body=%s)", startRec.Code, startRec.Body.String())
	}
	if !ctrl.IsWatching(created.ID, "page-1") {
		t.Fatal("expected controller to record active watch for page-1 after watching=true")
	}

	// Omitted watching must be rejected without stopping the active watch.
	omittedRec := postWatch(`{"page_id":"page-1"}`)
	if omittedRec.Code != http.StatusBadRequest {
		t.Fatalf("omitted watching status = %d, want 400 (body=%s)", omittedRec.Code, omittedRec.Body.String())
	}
	if !ctrl.IsWatching(created.ID, "page-1") {
		t.Fatal("omitted watching silently stopped the active watch for page-1")
	}

	// Null watching must be rejected without stopping the active watch.
	nullRec := postWatch(`{"page_id":"page-1","watching":null}`)
	if nullRec.Code != http.StatusBadRequest {
		t.Fatalf("null watching status = %d, want 400 (body=%s)", nullRec.Code, nullRec.Body.String())
	}
	if !ctrl.IsWatching(created.ID, "page-1") {
		t.Fatal("null watching silently stopped the active watch for page-1")
	}

	// Unknown fields remain strictly rejected.
	unknownRec := postWatch(`{"page_id":"page-1","watching":false,"extra":true}`)
	if unknownRec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400 (body=%s)", unknownRec.Code, unknownRec.Body.String())
	}
	if !ctrl.IsWatching(created.ID, "page-1") {
		t.Fatal("unknown-field payload silently stopped the active watch for page-1")
	}

	// Explicit false control stops the active watch.
	stopRec := postWatch(`{"page_id":"page-1","watching":false}`)
	if stopRec.Code != http.StatusOK {
		t.Fatalf("explicit false watch status = %d, want 200 (body=%s)", stopRec.Code, stopRec.Body.String())
	}
	var stopResp wire.PreviewWatchResult
	testutil.FailErr(t, "decode stop watch response", json.Unmarshal(stopRec.Body.Bytes(), &stopResp))
	if stopResp.Watching || stopResp.PageID != "page-1" {
		t.Fatalf("stop watch response = %+v, want page-1 watching=false", stopResp)
	}
	if ctrl.IsWatching(created.ID, "page-1") {
		t.Fatal("explicit watching=false failed to stop the active watch for page-1")
	}
}
