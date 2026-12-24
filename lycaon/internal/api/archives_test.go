package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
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
