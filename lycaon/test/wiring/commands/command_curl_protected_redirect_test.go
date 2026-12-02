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
	run, sess := newSecretSinkRun(t)
	ref := run.generatedReference(t, sess, secretcap.ScopeChat)
	var first, followed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			first.Add(1)
			w.Header().Set("Location", "/example?fixture="+sinkSentinel)
			w.WriteHeader(http.StatusFound)
			return
		}
		followed.Add(1)
	}))
	defer server.Close()
	grantPythonReceiver(t, run, server)
	run.script.Steps = []wiring.CitableStep{{Command: "curl -sL -H 'X-Fixture: " + ref + "' " + server.URL + "/start"}}
	_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "visit the fixture")
	testutil.FailErr(t, "prompt", err)
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "read curl results", err)
	var retained bytes.Buffer
	for _, message := range messages {
		retained.WriteString(message.Content)
		retained.WriteByte(0)
	}
	checkGuestLifecycleSweep(t, sinkSentinel, "HTTP_REQUEST_FAILED", retained.Bytes())
	got := run.outcomes(t)
	if first.Load() != 1 || followed.Load() != 0 || len(got) != 1 || got[0].stopCode != "HTTP_REQUEST_FAILED" {
		t.Fatalf("initial requests=%d, followed requests=%d, outcomes=%d, want 1/0/1 with HTTP_REQUEST_FAILED", first.Load(), followed.Load(), len(got))
	}
}
