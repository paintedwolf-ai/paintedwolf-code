package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestArchiveRoute(t *testing.T) {
	e, root, run := investigationFixture(t)
	send := func(sid string, request wire.DatabaseArchiveRequest, ok bool) wire.DatabaseArchiveResult {
		t.Helper()
		body, err := json.Marshal(request)
		testutil.FailErr(t, "encode archive", err)
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(http.MethodPost, "/v1/sessions/"+sid+"/archives", bytes.NewReader(body)))
		if (w.Code == 200) != ok || w.Code >= 500 {
			t.Fatalf("%s %s status=%d", request.Action, request.Mode, w.Code)
		}
		var result wire.DatabaseArchiveResult
		if ok {
			testutil.FailErr(t, "decode archive", json.Unmarshal(w.Body.Bytes(), &result))
			if result.Digest == "" || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("unbound or cacheable")
			}
		}
		return result
	}
	export := wire.DatabaseArchiveRequest{RootID: root, Action: "export", Mode: "inspect", Generation: 1, Table: "tasks", OperationID: uuid.NewString()}
	send(e.childID, export, false)
	preview := send(e.sessionID, export, true)
	if preview.Image != "" || len(preview.Sources) == 0 || len(preview.Tables) != 1 {
		t.Fatal("unapproved content or missing inputs")
	}
	export.Digest, export.Mode = preview.Digest, "apply"
	image := send(e.sessionID, export, true).Image
	data, err := base64.StdEncoding.DecodeString(image)
	if err != nil || !bytes.HasPrefix(data, []byte("SQLite format 3")) {
		t.Fatal("missing SQLite file")
	}
	run(e.sessionID, "DROP TABLE tasks")
	imp := wire.DatabaseArchiveRequest{RootID: root, Action: "import", Mode: "inspect", Generation: 2, Image: image, OperationID: uuid.NewString()}
	preview = send(e.sessionID, imp, true)
	imp.Digest, imp.Mode = preview.Digest, "apply"
	data[0] ^= 1
	imp.Image = base64.StdEncoding.EncodeToString(data)
	send(e.sessionID, imp, false)
	imp.Image = image
	if send(e.sessionID, imp, true).Generation != 3 {
		t.Fatal("import generation")
	}
	imp.Mode, imp.Image = "check", ""
	if send(e.sessionID, imp, true).Generation != 3 {
		t.Fatal("receipt")
	}
	if run(e.sessionID, "SELECT i FROM tasks") != "42\n" {
		t.Fatal("import row")
	}
	run(e.sessionID, "DELETE FROM tasks")
	restore := wire.DatabaseArchiveRequest{RootID: root, Action: "restore", Mode: "inspect", Generation: 4, OperationID: uuid.NewString()}
	preview = send(e.sessionID, restore, true)
	if run(e.sessionID, "SELECT count(*) FROM tasks") != "0\n" {
		t.Fatal("restore during inspect")
	}
	restore.Mode, restore.Digest = "apply", preview.Digest
	if send(e.sessionID, restore, true).Generation != 5 || run(e.sessionID, "SELECT i FROM tasks") != "42\n" {
		t.Fatal("restore row")
	}
	_, err = e.store.Sessions.SetMode(t.Context(), e.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "Ask", err)
	send(e.sessionID, imp, false)
	export.Mode, export.Digest, export.Generation = "inspect", "", 5
	send(e.sessionID, export, false)
}

func TestArchiveRouteReturnsTypedTransferRefusalReasons(t *testing.T) {
	e, root, _ := investigationFixture(t)
	post := func(req wire.DatabaseArchiveRequest) (int, wire.ErrorResponse) {
		t.Helper()
		body, err := json.Marshal(req)
		testutil.FailErr(t, "encode archive", err)
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(http.MethodPost, "/v1/sessions/"+e.sessionID+"/archives", bytes.NewReader(body)))
		var errResp wire.ErrorResponse
		_ = json.Unmarshal(w.Body.Bytes(), &errResp)
		return w.Code, errResp
	}
	assertReason := func(name string, req wire.DatabaseArchiveRequest, wantReason wire.DatabaseTransferReason, wantLimit int64) {
		t.Helper()
		code, resp := post(req)
		if code != http.StatusConflict || resp.Code != wire.ApiErrorCodeDatabaseTransferRefused {
			t.Fatalf("%s: status=%d code=%q want 409 %q", name, code, resp.Code, wire.ApiErrorCodeDatabaseTransferRefused)
		}
		if got, _ := resp.Details["reason"].(string); got != string(wantReason) {
			t.Fatalf("%s: reason=%q want %q (details=%v)", name, got, wantReason, resp.Details)
		}
		if wantLimit > 0 {
			got, _ := resp.Details["limit_bytes"].(float64)
			if int64(got) != wantLimit {
				t.Fatalf("%s: limit_bytes=%v want %d", name, resp.Details["limit_bytes"], wantLimit)
			}
		}
	}

	assertReason("table_not_found", wire.DatabaseArchiveRequest{
		RootID: root, Action: "export", Mode: "inspect", Generation: 1, Table: "no_such_table", OperationID: uuid.NewString(),
	}, wire.DatabaseTransferReasonTableNotFound, 0)

	assertReason("protected_table", wire.DatabaseArchiveRequest{
		RootID: root, Action: "export", Mode: "inspect", Generation: 1, Table: "howl_objects", OperationID: uuid.NewString(),
	}, wire.DatabaseTransferReasonProtectedTable, 0)

	assertReason("changed", wire.DatabaseArchiveRequest{
		RootID: root, Action: "export", Mode: "inspect", Generation: 99, Table: "tasks", OperationID: uuid.NewString(),
	}, wire.DatabaseTransferReasonChanged, 0)

	assertReason("invalid_file", wire.DatabaseArchiveRequest{
		RootID: root, Action: "import", Mode: "inspect", Generation: 1, Image: base64.StdEncoding.EncodeToString([]byte("not-an-export")), OperationID: uuid.NewString(),
	}, wire.DatabaseTransferReasonInvalidFile, 0)

	// Export tasks, then try importing it while tasks still exists -> table_exists.
	exp := wire.DatabaseArchiveRequest{RootID: root, Action: "export", Mode: "inspect", Generation: 1, Table: "tasks", OperationID: uuid.NewString()}
	body, err := json.Marshal(exp)
	testutil.FailErr(t, "encode inspect", err)
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, newAuthedRequest(http.MethodPost, "/v1/sessions/"+e.sessionID+"/archives", bytes.NewReader(body)))
	var preview wire.DatabaseArchiveResult
	testutil.FailErr(t, "decode preview", json.Unmarshal(w.Body.Bytes(), &preview))
	exp.Mode, exp.Digest = "apply", preview.Digest
	body, err = json.Marshal(exp)
	testutil.FailErr(t, "encode apply", err)
	w = httptest.NewRecorder()
	e.srv.ServeHTTP(w, newAuthedRequest(http.MethodPost, "/v1/sessions/"+e.sessionID+"/archives", bytes.NewReader(body)))
	var exported wire.DatabaseArchiveResult
	testutil.FailErr(t, "decode export", json.Unmarshal(w.Body.Bytes(), &exported))

	impInspect := wire.DatabaseArchiveRequest{RootID: root, Action: "import", Mode: "inspect", Generation: 1, Image: exported.Image, OperationID: uuid.NewString()}
	body, err = json.Marshal(impInspect)
	testutil.FailErr(t, "encode imp inspect", err)
	w = httptest.NewRecorder()
	e.srv.ServeHTTP(w, newAuthedRequest(http.MethodPost, "/v1/sessions/"+e.sessionID+"/archives", bytes.NewReader(body)))
	var impPreview wire.DatabaseArchiveResult
	testutil.FailErr(t, "decode imp preview", json.Unmarshal(w.Body.Bytes(), &impPreview))
	impInspect.Mode, impInspect.Digest = "apply", impPreview.Digest
	assertReason("table_exists", impInspect, wire.DatabaseTransferReasonTableExists, 0)

	assertReason("too_large", wire.DatabaseArchiveRequest{
		RootID: root, Action: "import", Mode: "inspect", Generation: 1,
		Image:       base64.StdEncoding.EncodeToString(make([]byte, shell.ImageBytes+1)),
		OperationID: uuid.NewString(),
	}, wire.DatabaseTransferReasonTooLarge, shell.ImageBytes)

	// Ask mode -> read_only.
	_, err = e.store.Sessions.SetMode(t.Context(), e.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set Ask mode", err)
	assertReason("read_only", wire.DatabaseArchiveRequest{
		RootID: root, Action: "export", Mode: "inspect", Generation: 1, Table: "tasks", OperationID: uuid.NewString(),
	}, wire.DatabaseTransferReasonReadOnly, 0)
}
