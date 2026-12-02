package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func pythonRecordSession(t *testing.T) (*secretSinkRun, string) {
	t.Helper()
	run, sess := newSecretSinkRun(t)
	if run.h.Commands.PortablePython() == nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" || os.Getenv("PW_PORTABLE_PYTHON_IMAGE_DIR") != "" {
			t.Fatal("staged Python runtime did not load")
		}
		t.Skip("requires staged Portable Python")
	}
	put, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{
		ProjectID: sess.ProjectID, ChatSessionID: run.session, SessionID: run.session, OperationID: uuid.NewString(),
		Name: "GRAFANA_PASS", Purpose: "receipt screening", Scope: secretcap.ScopeChat, Origin: secretcap.OriginGenerated, Value: sinkSentinel, Format: secretcap.FormatAlphanumeric, EntropyBits: 128,
	})
	testutil.FailErr(t, "store scoped fixture", err)
	return run, put.Metadata.Reference
}

func recordScript(code string) wiring.CitableStep {
	return wiring.CitableStep{Tool: "python", Args: map[string]any{"code": code}}
}

func runRecordSteps(t *testing.T, run *secretSinkRun, steps ...wiring.CitableStep) []*wire.ToolResult {
	t.Helper()
	run.script.Steps = steps
	_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "Run the prepared scripts")
	testutil.FailErr(t, "run prepared steps", err)
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "load transcript", err)
	var results []*wire.ToolResult
	for _, msg := range messages {
		if msg.Role == wire.MessageRoleTool && msg.ToolResult != nil {
			results = append(results, msg.ToolResult)
		}
	}
	if len(results) != len(steps) {
		t.Fatalf("received %d tool results for %d steps", len(results), len(steps))
	}
	return results
}

func recordPlaces(t *testing.T, result *wire.ToolResult, want ...string) {
	t.Helper()
	var places []string
	for _, feedback := range result.Feedback {
		if feedback.Code != toolrejection.SecretReferenceNotResolvedCode {
			continue
		}
		raw, err := json.Marshal(feedback.Details["secret_unresolved_places"])
		testutil.FailErr(t, "encode place counts", err)
		var group []string
		testutil.FailErr(t, "decode place counts", json.Unmarshal(raw, &group))
		places = append(places, group...)
	}
	slices.Sort(places)
	slices.Sort(want)
	if !slices.Equal(places, want) {
		t.Fatalf("unresolved places count = %d, expected %d; expected names and counts did not match", len(places), len(want))
	}
}

func TestPythonFinishedRunReportsReferencePlaces(t *testing.T) {
	run, ref := pythonRecordSession(t)
	const prefix = "import os, sys\nv=os.environ['GRAFANA_PASS']\n"
	run.seed(t, "untouched.txt", ref)
	run.seed(t, "test_reference.py", "def test_variable():\n    import os\n    print(os.environ['GRAFANA_PASS'])\n")
	results := runRecordSteps(t, run,
		recordScript(prefix+"print(v)"),
		recordScript(prefix+"open('config.ini','w').write('password='+v)"),
		recordScript(prefix+"open('first.ini','w').write(v*2)\nopen('second.ini','w').write(v)\nprint(v,file=sys.stderr)"),
		recordScript(prefix+"open('transient.txt','w').write(v)\nos.remove('transient.txt')"),
		recordScript(prefix+"print(v*10000)"),
		wiring.CitableStep{Command: "pytest -s -q test_reference.py"},
	)
	for _, result := range results {
		if result.Outcome != wire.ToolResultOutcomeCompleted {
			t.Fatalf("tool %s ended with outcome %s", result.Tool, result.Outcome)
		}
	}
	recordPlaces(t, results[0], "stdout (1)")
	if !strings.Contains(results[0].Content, ref) {
		t.Fatal("printed reference missing")
	}
	recordPlaces(t, results[1], "config.ini (1)")
	if run.file(t, filepath.Join(run.dir, "config.ini")) != "password="+ref {
		t.Fatal("published configuration changed")
	}
	recordPlaces(t, results[2], "first.ini (2)", "second.ini (1)", "stderr (1)")
	recordPlaces(t, results[3])
	recordPlaces(t, results[4], "stdout (10000)")
	if len(results[4].Content) >= 1<<20 {
		t.Fatal("result exceeded output limit")
	}
	recordPlaces(t, results[5], "stdout (1)")
}

// P5/Q4/Q6 formerly left printed and published references unexplained, kept
// the query in admissions and exceptions, and stored the literal secret in source.
func TestPythonRequestEvidenceContainsOnlyOriginAndPath(t *testing.T) {
	run, _ := pythonRecordSession(t)
	var received atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Store(r.URL.Query().Get("token") == "query-marker-789" && r.Header.Get("X-Api-Key") == sinkSentinel)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	dead, err := net.Listen("tcp4", "127.0.0.1:0")
	testutil.FailErr(t, "reserve closed port", err)
	closedURL := "http://" + dead.Addr().String()
	testutil.FailErr(t, "close listener", dead.Close())
	for _, address := range []string{server.URL, closedURL} {
		u, err := url.Parse(address)
		testutil.FailErr(t, "parse receiver", err)
		p, err := strconv.ParseUint(u.Port(), 10, 16)
		testutil.FailErr(t, "parse receiver port", err)
		if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{uint16(p)}, "python-records", "fixture", nil) {
			t.Fatal("port grant failed")
		}
	}
	request := fmt.Sprintf("import os, requests\nr=requests.get(%q,headers={'X-Api-Key':os.environ['GRAFANA_PASS']})\nprint(r.status_code)", server.URL+"/path?token=query-marker-789")
	closed := fmt.Sprintf("import requests\ntry:\n    requests.get(%q)\nexcept requests.RequestException as e:\n    print(str(e))", closedURL+"/path?token=query-marker-789")
	results := runRecordSteps(t, run, recordScript(request), recordScript(closed), recordScript(fmt.Sprintf("literal=%q\nprint('done')", sinkSentinel)))
	if !received.Load() {
		t.Fatal("receiver missed authorized request")
	}
	recordPlaces(t, results[0])
	if strings.Contains(results[1].Content, "query-marker-789") || !strings.Contains(results[1].Content, "/path") {
		t.Fatal("exception did not retain only recipient and path")
	}
	assertPythonReceipts(t)
}

func assertPythonReceipts(t *testing.T) {
	t.Helper()
	dir := filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts")
	files, err := os.ReadDir(dir)
	testutil.FailErr(t, "open receipts", err)
	foundSource, foundPath := false, false
	for _, file := range files {
		body, err := os.ReadFile(filepath.Join(dir, file.Name()))
		testutil.FailErr(t, "read receipt", err)
		for _, form := range append([]string{sinkSentinel}, secretmatch.EncodedForms(sinkSentinel)...) {
			if bytes.Contains(body, []byte(form)) {
				t.Fatal("receipt contained managed bytes")
			}
		}
		switch file.Name() {
		case "executions.jsonl":
			foundSource = bytes.Contains(body, []byte("literal="))
		case "http.jsonl":
			for _, line := range bytes.Split(bytes.TrimSpace(body), []byte{'\n'}) {
				var rec pythonevidence.LedgerHTTP
				testutil.FailErr(t, "decode HTTP evidence", json.Unmarshal(line, &rec))
				if rec.Record.Method == "GET" && strings.HasSuffix(rec.Record.URL, "/path") {
					foundPath = true
				}
			}
			fallthrough
		case "admissions.jsonl":
			if bytes.Contains(body, []byte("query-marker-789")) {
				t.Fatal("query persisted in admission evidence")
			}
		}
	}
	if !foundPath || !foundSource {
		t.Fatalf("present HTTP method and path %v, submitted source %v", foundPath, foundSource)
	}
}
