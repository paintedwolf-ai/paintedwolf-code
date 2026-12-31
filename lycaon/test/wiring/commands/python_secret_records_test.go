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
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func pythonRecordSession(t *testing.T, opts ...wiring.Option) (*secretSinkRun, string) {
	t.Helper()
	run, sess := newSecretSinkRun(t, opts...)
	requirePythonHTTPRuntime(t, run)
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
	done := make(chan error, 1)
	go func() {
		_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "Run the prepared scripts")
		done <- err
	}()
	owner := run.h.OwnerCtx(t, t.Context())
	kind := wire.CheckpointKindToolApproval
	testutil.WaitFor(t, "prepared scripts and delivery approval", func() bool {
		select {
		case err := <-done:
			testutil.FailErr(t, "run prepared steps", err)
			return true
		default:
		}
		pending, err := run.h.Sessions.Checkpoints.ListPending(t.Context(), run.session, &kind)
		testutil.FailErr(t, "look up approval", err)
		for _, card := range pending {
			_, err = run.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOption(owner, run.session, card.ID, card.ToolApproval.Plan.RecommendedOptionID)
			testutil.FailErr(t, "approve delivery", err)
		}
		return false
	})
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "load transcript", err)
	var results []*wire.ToolResult
	for _, msg := range messages {
		encoded, err := json.Marshal(msg)
		testutil.FailErr(t, "encode transcript entry", err)
		for _, form := range append([]string{sinkSentinel}, secretmatch.EncodedForms(sinkSentinel)...) {
			if bytes.Contains(encoded, []byte(form)) {
				t.Fatal("transcript entry contained managed bytes")
			}
		}
		if msg.Role == wire.MessageRoleTool && msg.ToolResult != nil {
			results = append(results, msg.ToolResult)
		}
	}
	if len(results) != len(steps) {
		t.Fatalf("received %d tool results for %d steps", len(results), len(steps))
	}
	return results
}

func TestPythonRequestEvidenceContainsOnlyOriginAndPath(t *testing.T) {
	run, ref := pythonRecordSession(t)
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
		if !grantLoopbackConnect(run.h, run.session, []uint16{uint16(p)}, uuid.NewString()) {
			t.Fatal("port grant failed")
		}
	}
	request := fmt.Sprintf("import os, requests\nr=requests.get(%q,headers={'X-Api-Key':%q})\nprint(r.status_code)", server.URL+"/path?token=query-marker-789", ref)
	closed := fmt.Sprintf("import requests\ntry:\n    requests.get(%q)\nexcept requests.RequestException as e:\n    print(str(e))", closedURL+"/path?token=query-marker-789")
	results := runRecordSteps(t, run, recordScript(request), recordScript(closed), recordScript(fmt.Sprintf("literal=%q\nprint('done')", sinkSentinel)))
	if !received.Load() {
		t.Fatal("receiver missed authorized request")
	}
	recordPlaces(t, results[0])
	if strings.Contains(results[1].Content, "query-marker-789") || !strings.Contains(results[1].Content, "/path") {
		t.Fatal("exception did not retain only recipient and path")
	}
	var raw string
	err = run.h.DB.QueryRowContext(t.Context(), `SELECT tool_calls_json FROM messages WHERE session_id=? AND role='assistant' AND instr(tool_calls_json, 'literal=')>0`, run.session).Scan(&raw)
	testutil.FailErr(t, "read stored arguments for literal-source call", err)
	var calls []wire.ToolCall
	testutil.FailErr(t, "decode stored arguments", json.Unmarshal([]byte(raw), &calls))
	found := false
	for _, c := range calls {
		code, _ := c.Args["code"].(string)
		if c.Name == "python" && strings.Contains(code, "literal=") && strings.Contains(code, "print('done')") {
			found = true
		}
	}
	if !found {
		t.Fatal("stored Python arguments row did not retain the public source surrounding the value")
	}
	for _, form := range append([]string{sinkSentinel}, secretmatch.EncodedForms(sinkSentinel)...) {
		if strings.Contains(raw, form) {
			t.Fatal("stored Python call arguments contained managed bytes")
		}
	}
	assertPythonReceipts(t, server.URL, closedURL)
}

func assertPythonReceipts(t *testing.T, origins ...string) {
	t.Helper()
	dir := filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts")
	files, err := os.ReadDir(dir)
	testutil.FailErr(t, "open receipts", err)
	foundSource := false
	seenOrigins := map[string]bool{}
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
				if len(bytes.TrimSpace(line)) == 0 {
					continue
				}
				var rec pythonevidence.LedgerHTTP
				testutil.FailErr(t, "decode HTTP evidence", json.Unmarshal(line, &rec))
				if rec.Record.Method == "GET" {
					for _, origin := range origins {
						if rec.Record.URL == origin+"/path" {
							seenOrigins[origin] = true
						}
					}
				}
			}
			fallthrough
		case "admissions.jsonl":
			if bytes.Contains(body, []byte("query-marker-789")) {
				t.Fatal("query persisted in admission evidence")
			}
		}
	}
	for _, origin := range origins {
		if !seenOrigins[origin] {
			t.Fatalf("missing GET %s/path HTTP receipt (seen=%v)", origin, seenOrigins)
		}
	}
	if !foundSource {
		t.Fatalf("submitted source missing from executions.jsonl")
	}
}

func TestPythonRefusedRedirectDurableEvidence(t *testing.T) {
	from, to, ref := runManagedRedirectCase(t, "/landed/"+sinkSentinel+"?token=query-marker-789", true, true)
	assertRefusedRedirectReceipts(t, from, to, ref)
}

func TestPythonRefusedMalformedRedirectDurableEvidence(t *testing.T) {
	from, to, ref := runManagedRedirectFixture(t, "/landed?k=s%61mple&bad=%zz", "sample", true, true)
	assertRefusedRedirectReceipts(t, from, to, ref)
}

func assertRefusedRedirectReceipts(t *testing.T, from, to, ref string) {
	t.Helper()
	gotStop := false
	for _, line := range refusedRecordLines(t, "executions.jsonl") {
		var execution pythonevidence.ExecutionRecord
		testutil.FailErr(t, "decode execution receipt", json.Unmarshal(line, &execution))
		if execution.Stop != nil && execution.Stop.Code == policycode.HttpRequestFailed && strings.Contains(execution.Stop.Reason, to) {
			if len(execution.Stop.Redirects) != 1 {
				t.Fatal("missing durable stop redirect")
			}
			hop := execution.Stop.Redirects[0]
			if hop.URL != from || hop.Location != to || hop.Status != http.StatusFound || !slices.Equal(hop.RedirectSecretReferences, []string{ref}) || !slices.Equal(execution.Stop.RedirectSecretReferences, []string{ref}) {
				t.Fatal("durable stop lost its reviewed hop or reference")
			}
			gotStop = true
		}
	}
	if !gotStop {
		t.Fatal("persisted request stop did not name the refused recipient and path")
	}
	for _, line := range refusedRecordLines(t, "http.jsonl") {
		var event pythonevidence.LedgerHTTP
		testutil.FailErr(t, "decode durable redirect evidence", json.Unmarshal(line, &event))
		record := event.Record
		if record.URL != from || len(record.Redirects) != 1 {
			continue
		}
		hop := record.Redirects[0]
		if record.Method != "GET" || record.Decision != "stop" || record.StopCode != policycode.HttpRequestFailed || hop.FromURL != from || hop.ToURL != to || hop.StatusCode != http.StatusFound || hop.Admitted || !slices.Equal(hop.RedirectSecretReferences, []string{ref}) {
			t.Fatal("persisted redirect disagrees with the refusal, reviewed target, or reference")
		}
		return
	}
	t.Fatal("no durable HTTP record for the refused redirect")
}

func refusedRecordLines(t *testing.T, name string) [][]byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts", name))
	testutil.FailErr(t, "read "+name, err)
	if bytes.Contains(raw, []byte("query-marker-789")) {
		t.Fatal("refused hop stored the query in " + name)
	}
	for _, form := range append([]string{sinkSentinel}, secretmatch.EncodedForms(sinkSentinel)...) {
		if bytes.Contains(raw, []byte(form)) {
			t.Fatal("refused hop stored managed bytes in " + name)
		}
	}
	return bytes.Split(bytes.TrimSpace(raw), []byte{'\n'})
}
