package security

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestSessionQueueGetOpenAPI(t *testing.T) {
	h := wiring.BuildForTest(t)
	dir := t.TempDir()
	sess := createSessionHTTP(t, h.Server, dir)

	req := AuthedRequest(t, http.MethodGet, "/v1/sessions/"+sess.ID+"/queue", nil)
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	AssertResponseMatchesOpenAPI(t, w, http.MethodGet, "/v1/sessions/{id}/queue", map[string]string{"id": sess.ID})
}

func TestSessionQueueMutateOpenAPI(t *testing.T) {
	h := wiring.BuildForTest(t)
	dir := t.TempDir()
	sess := createSessionHTTP(t, h.Server, dir)

	req := AuthedRequest(t, http.MethodPatch, "/v1/sessions/"+sess.ID+"/queue",
		strings.NewReader(`{"op":"hold","hold":true}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	AssertResponseMatchesOpenAPI(t, w, http.MethodPatch, "/v1/sessions/{id}/queue", map[string]string{"id": sess.ID})
	var mutated wire.SessionQueueState
	testutil.FailErr(t, "decode mutated queue state", json.Unmarshal(w.Body.Bytes(), &mutated))
	if !mutated.Hold {
		t.Fatalf("PATCH response hold = %t, want true", mutated.Hold)
	}
	getW := httptest.NewRecorder()
	h.Server.ServeHTTP(getW, AuthedRequest(t, http.MethodGet, "/v1/sessions/"+sess.ID+"/queue", nil))
	if getW.Code != http.StatusOK {
		t.Fatalf("GET queue status = %d body = %s", getW.Code, getW.Body.String())
	}
	var fresh wire.SessionQueueState
	testutil.FailErr(t, "decode fresh queue state", json.Unmarshal(getW.Body.Bytes(), &fresh))
	if !fresh.Hold {
		t.Fatalf("fresh GET queue hold = %t, want true", fresh.Hold)
	}
}

func TestSessionQueueUnknownOpRejected(t *testing.T) {
	h := wiring.BuildForTest(t)
	dir := t.TempDir()
	sess := createSessionHTTP(t, h.Server, dir)

	req := AuthedRequest(t, http.MethodPatch, "/v1/sessions/"+sess.ID+"/queue",
		strings.NewReader(`{"op":"nonsense"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body = %s", w.Code, w.Body.String())
	}
}
