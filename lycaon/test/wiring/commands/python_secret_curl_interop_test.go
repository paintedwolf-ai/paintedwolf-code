package commands

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

// Both surfaces use one explicit variable and the same recipient. A file body
// crosses the two entry points without putting a credential in the workspace.
func TestManagedVariableCurlAndPythonShareRequestOwners(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonSecretGuest(t, run)
	put, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{
		OperationID: uuid.NewString(), ProjectID: sess.ProjectID, SessionID: run.session, ChatSessionID: run.session,
		Name: "Grafana password", Variable: "GRAFANA_PASS", Purpose: "shared request qualification", Scope: secretcap.ScopeChat,
		Origin: secretcap.OriginGenerated, Value: sinkSentinel, Format: secretcap.FormatBase64URL, EntropyBits: 256,
	})
	testutil.FailErr(t, "store named variable", err)
	const payload = "portable shared source"
	run.seed(t, "payload.txt", payload)
	var auth, body, followed atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer second.Close()
	block := bytes.Repeat([]byte{'x'}, 32<<10)
	const limit = 64 << 20
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "admin" || pass != sinkSentinel {
			t.Error("receiver missed the authorized credential")
			return
		}
		auth.Add(1)
		switch r.URL.Path {
		case "/body":
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != payload || r.Method != "POST" {
				t.Error("file body changed before delivery")
				return
			}
			body.Add(1)
			_, _ = io.WriteString(w, "accepted")
		case "/limit":
			w.(http.Flusher).Flush()
			for emitted := 0; emitted < limit; emitted += len(block) {
				if _, err := w.Write(block); err != nil {
					return
				}
			}
		case "/redirect":
			w.Header().Set("Location", second.URL+"/destination/"+pass)
			w.WriteHeader(http.StatusFound)
		default:
			t.Error("unplanned receiver path")
		}
	}))
	defer first.Close()
	grantPythonReceiver(t, run, first, second)
	const curl = `curl -sS -u admin:"$GRAFANA_PASS" `
	results := runRecordSteps(t, run,
		wiring.CitableStep{Command: curl + "--data-binary @payload.txt " + first.URL + "/body"},
		recordScript("import os, requests\nwith open('payload.txt','rb') as f:\n    r=requests.post("+strconv.Quote(first.URL+"/body")+",auth=('admin',os.environ['GRAFANA_PASS']),data=f.read())\nprint(r.text)"),
		wiring.CitableStep{Command: curl + first.URL + "/limit | wc -c"},
		wiring.CitableStep{Command: curl + "-L " + first.URL + "/redirect"},
	)
	if auth.Load() != 4 || body.Load() != 2 || followed.Load() != 0 {
		t.Fatalf("authenticated=%d file bodies=%d redirect arrivals=%d", auth.Load(), body.Load(), followed.Load())
	}
	if !strings.Contains(results[1].Content, "accepted") {
		t.Fatal("Python file-body request did not complete")
	}
	for _, tc := range []struct {
		pos    int
		stdout string
	}{{0, "accepted"}, {2, strconv.Itoa(limit)}} {
		out := run.h.SettledCommandOutcome(t, run.session, results[tc.pos].Content)
		if out.Status != 0 || strings.TrimSpace(out.Stdout) != tc.stdout {
			t.Fatal("native command did not complete with its expected body")
		}
	}
	if !strings.Contains(results[3].Content, "HTTP_REQUEST_FAILED") {
		t.Fatal("managed redirect was not refused")
	}
	history, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Uses(t.Context(), sess.ProjectID, put.Metadata.Reference, 0)
	testutil.FailErr(t, "read shared delivery history", err)
	if len(history.Items) != 4 {
		t.Fatalf("delivery history has %d entries, expected 4", len(history.Items))
	}
}
