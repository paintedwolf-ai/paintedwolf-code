package commands

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestCommandCurlRefusesProtectedRedirect(t *testing.T) {
	t.Run("same-origin", func(t *testing.T) {
		checkCurlProtectedRedirect(t, sinkSentinel, "/example?fixture="+sinkSentinel, false)
	})
	for _, tc := range malformedLocationCases {
		t.Run(tc.name, func(t *testing.T) { checkCurlProtectedRedirect(t, tc.value, tc.path+tc.query, true) })
	}
}

func checkCurlProtectedRedirect(t *testing.T, value, location string, other bool) {
	t.Helper()
	run, sess := newSecretSinkRun(t)
	put, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{ProjectID: sess.ProjectID, ChatSessionID: run.session, SessionID: run.session, OperationID: "curl-redirect", Name: "redirect fixture", Purpose: "request screening", Scope: secretcap.ScopeChat, Origin: secretcap.OriginGenerated, Value: value, Format: secretcap.FormatBase64URL, EntropyBits: 128})
	testutil.FailErr(t, "create native redirect fixture", err)
	ref := put.Metadata.Reference
	var first, followed atomic.Int32
	var receivers []*httptest.Server
	if other {
		second := testutil.CountConnections(&followed)
		defer second.Close()
		receivers = append(receivers, second)
		location = second.URL + location
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			first.Add(1)
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
			return
		}
		followed.Add(1)
	}))
	defer server.Close()
	grantPythonReceiver(t, run, append(receivers, server)...)
	run.script.Steps = []wiring.CitableStep{{Command: "curl -sLiv -H 'X-Fixture: " + ref + "' " + server.URL + "/start"}}
	_, err = run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "visit the fixture")
	testutil.FailErr(t, "prompt", err)
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "read curl results", err)
	var retained bytes.Buffer
	for _, message := range messages {
		retained.WriteString(message.Content)
		retained.WriteByte(0)
	}
	checkGuestLifecycleSweep(t, value, "HTTP_REQUEST_FAILED", retained.Bytes())
	got := run.outcomes(t)
	if first.Load() != 1 || followed.Load() != 0 || len(got) != 1 || got[0].stopCode != "HTTP_REQUEST_FAILED" {
		t.Fatalf("initial requests=%d, followed requests=%d, outcomes=%d, want 1/0/1 with HTTP_REQUEST_FAILED", first.Load(), followed.Load(), len(got))
	}
}
