package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostlock"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// recordedResults is a chat whose results were recorded before their secrets
// were known.
type recordedResults struct {
	t       *testing.T
	runtime *Runtime
	store   *sessionstore.Repositories
	service *transcript.Service
	matcher *secretmatch.Matcher
	dataDir string
	guard   *hostlock.Claim
}

func newRecordedResults(t *testing.T) *recordedResults {
	t.Helper()
	b, matcher, store, _ := managedScreeningFixture(t)
	dataDir := t.TempDir()
	store.SetDataDir(dataDir)
	var path string
	testutil.FailErr(t, "locate database", store.DB().QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&path))
	mgr := session.NewHost(store, session.Models{Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	service := mgr.Runner.Transcript
	service.SetRedactor(func(ctx context.Context, message wire.Message) (wire.Message, bool) {
		return llm.RedactMessageForStorage(ctx, matcher, message)
	})
	service.SetSweepEvidence(b.Capabilities().ScreeningValues)
	return &recordedResults{t: t, runtime: b, store: store, service: service, matcher: matcher, dataDir: dataDir, guard: testdbfixture.ClaimStore(t, path)}
}

// deliver records a result and stores the message that cites it, as a turn does.
func (r *recordedResults) deliver(sessionID, tool string, args map[string]any, content string) string {
	r.t.Helper()
	handle, patched, err := r.store.Evidence.CommitEvidenceToolResult(r.t.Context(), sessionID, r.dataDir, tool, args, content)
	testutil.FailErr(r.t, "record "+tool+" result", err)
	if handle == "" {
		r.t.Fatalf("%s recorded no result", tool)
	}
	testutil.FailErr(r.t, "deliver "+tool+" result", r.store.Transcript.AppendMessages(r.t.Context(), sessionID, wire.Message{
		ID: sessionID + "-" + handle, Role: wire.MessageRoleTool, Content: "[" + handle + "]\n" + patched,
		EvidenceHandles: []string{handle}, ToolResult: &wire.ToolResult{Tool: tool, ToolCallID: "call-" + handle, ToolArgs: args},
	}))
	return handle
}

func (r *recordedResults) learn(name, value string) string {
	r.t.Helper()
	put, err := r.runtime.Capabilities().Put(r.t.Context(), secretcap.PutRequest{
		ProjectID: testdbseed.DefaultProjectID, OperationID: "learn-" + name, Name: name, Purpose: "screen earlier results",
		Scope: secretcap.ScopeProject, Origin: secretcap.OriginFileMarked, PersonID: testdbseed.OwnerID(r.t, r.store.DB()), Value: value,
	})
	testutil.FailErr(r.t, "learn "+name, err)
	return put.Metadata.Reference
}

func (r *recordedResults) reclaim() {
	r.t.Helper()
	_, err := contentblob.RunGCBatch(r.t.Context(), contentblob.GCDeps{
		Database: r.store.DB(), Queries: db.New(r.store.DB()), DataDir: r.dataDir, Guard: r.guard,
	})
	testutil.FailErr(r.t, "reclaim bodies", err)
}

func (r *recordedResults) record(sessionID, handle string) evidence.Record {
	r.t.Helper()
	ledger, err := r.store.Evidence.LoadLedger(r.t.Context(), sessionID)
	testutil.FailErr(r.t, "load ledger", err)
	record, ok := evidence.ResolveHandle(ledger, handle)
	if !ok {
		r.t.Fatalf("ledger lost %s", handle)
	}
	return record
}

// copiesOf names every stored row and body that still holds one of the texts.
func (r *recordedResults) copiesOf(texts ...string) []string {
	r.t.Helper()
	ctx := r.t.Context()
	var found []string
	note := func(where, stored string) {
		for _, text := range texts {
			if strings.Contains(stored, text) {
				found = append(found, fmt.Sprintf("%s holds %q", where, text))
			}
		}
	}
	for _, table := range r.strings(`SELECT name FROM sqlite_master WHERE type = 'table' AND sql NOT LIKE 'CREATE VIRTUAL%'`) {
		rows, err := r.store.DB().QueryContext(ctx, `SELECT * FROM "`+table+`"`)
		testutil.FailErr(r.t, "read "+table, err)
		columns, err := rows.Columns()
		testutil.FailErr(r.t, "read columns of "+table, err)
		for rows.Next() {
			values, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			testutil.FailErr(r.t, "scan "+table, rows.Scan(into...))
			for i, value := range values {
				switch value := value.(type) {
				case string:
					note(table+"."+columns[i], value)
				case []byte:
					note(table+"."+columns[i], string(value))
				}
			}
		}
		testutil.FailErr(r.t, "list "+table, rows.Err())
		testutil.FailErr(r.t, "close "+table, rows.Close())
	}
	for _, index := range r.strings(`SELECT name FROM sqlite_master WHERE sql LIKE 'CREATE VIRTUAL TABLE%fts5%'`) {
		for _, text := range texts {
			phrase := `"` + strings.ReplaceAll(text, `"`, `""`) + `"`
			for range r.strings(`SELECT rowid FROM "`+index+`" WHERE "`+index+`" MATCH ?`, phrase) {
				found = append(found, fmt.Sprintf("%s finds %q", index, text))
			}
		}
	}
	for _, sha := range r.strings(`SELECT sha256 FROM content_blob_objects`) {
		raw, err := contentblob.Read(contentblob.StoreFor(r.dataDir, testdbseed.DefaultProjectID), sha)
		testutil.FailErr(r.t, "read body", err)
		note("body "+sha[:8], string(raw))
		var lines []string
		testutil.FailErr(r.t, "decode body", json.Unmarshal(raw, &lines))
		note("body "+sha[:8], strings.Join(lines, "\n"))
	}
	return found
}

func (r *recordedResults) strings(query string, args ...any) []string {
	r.t.Helper()
	rows, err := r.store.DB().QueryContext(r.t.Context(), query, args...)
	testutil.FailErr(r.t, "query", err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var value string
		testutil.FailErr(r.t, "scan", rows.Scan(&value))
		out = append(out, value)
	}
	testutil.FailErr(r.t, "list", rows.Err())
	return out
}

func (r *recordedResults) body(sessionID, handle string) string {
	r.t.Helper()
	return r.strings(`SELECT content_blob_sha256 FROM evidence_records WHERE session_id = ? AND handle = ?`, sessionID, handle)[0]
}

func deliveredPage(t *testing.T, path, page string) evidence.DeliveredSourceObservation {
	t.Helper()
	sum := sha256.Sum256([]byte(page))
	size := int64(len(page))
	pin := toolcontract.SourcePin{SourceID: "window:" + path, Revision: "revision:one", Representation: toolcontract.UTF8SourceBytes, SHA256: hex.EncodeToString(sum[:]), EndByte: size}
	observation, err := evidence.ConfirmDeliveredSource(path, pin, []byte(page), []byte(page), toolcontract.StreamSourceMapping{Source: pin, SourceEndByte: size, OutputEndByte: size}, "response:one", "delivery:one")
	testutil.FailErr(t, "confirm delivered page", err)
	return observation
}

func jsonText(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	testutil.FailErr(t, "encode result", err)
	return string(raw)
}

func TestSweepLeavesNoStoredCopyOfALateSecret(t *testing.T) {
	r := newRecordedResults(t)
	const (
		token  = "orchard-late-token-4b7e19"
		quoted = `orchard"late\quoted-72c5d0`
		first  = "orchard-late-key-line-one-8f3a"
		second = "orchard-late-key-line-two-c61d"
		key    = first + "\n" + second
	)
	ctx := t.Context()
	testdbseed.InsertChildSession(t, r.store.DB(), "worker-1", "root-1")
	page := "public opening\ntoken=" + token + "\n" + key + "\npublic closing"

	command := r.deliver("root-1", "command", map[string]any{"command": "show settings"}, jsonText(t, map[string]any{"exit_code": 0, "stdout": page + "\n" + quoted}))
	read := r.deliver("root-1", "read", map[string]any{"path": "notes.txt"}, jsonText(t, map[string]any{"path": "notes.txt", "content": "1|public opening\n2|token=" + token + "\n3|public closing", "offset": 1, "end_line": 3}))
	r.deliver("root-1", "grep", map[string]any{"pattern": "late", "path": "."}, jsonText(t, map[string]any{"matches": []map[string]any{
		{"path": "notes.txt", "line": 2, "content": "token=" + token},
		{"path": "notes.txt", "line": 3, "content": first},
		{"path": "notes.txt", "line": 4, "content": second},
	}}))
	r.deliver("root-1", "web_search", map[string]any{"query": "settings"}, jsonText(t, map[string]any{"results": []map[string]any{
		{"url": "https://example.test/?key=" + token, "title": "Settings " + token},
	}}))
	r.deliver("worker-1", "command", map[string]any{"command": "show token"}, jsonText(t, map[string]any{"exit_code": 0, "stdout": token}))
	source, err := r.store.Evidence.CommitDeliveredSource(ctx, "root-1", deliveredPage(t, "notes.txt", page+"\n"))
	testutil.FailErr(t, "record delivered page", err)
	tx, err := r.store.DB().BeginTx(ctx, nil)
	testutil.FailErr(t, "begin watch delivery", err)
	watch, err := r.store.Evidence.MintWatchMatchReceiptTx(ctx, tx, "root-1", testdbseed.DefaultProjectID, page)
	testutil.FailErr(t, "record watch match", err)
	testutil.FailErr(t, "commit watch delivery", tx.Commit())
	testutil.FailErr(t, "record a worker's outside source", r.store.Evidence.UpsertEvidenceRecord(ctx, "root-1", evidence.Record{
		Handle: evidence.WorkerURLHandlePrefix + "1", Kind: "web", URL: "https://example.test/?key=" + token, UntrustedContent: true,
	}))

	assertCitationsHold := func(when string) {
		t.Helper()
		for handle, closing := range map[string]int{read: 3, source: 5} {
			record := r.record("root-1", handle)
			for line, excerpt := range map[int]string{1: "public opening", closing: "public closing"} {
				if ok, reason := evidence.VerifyFileRegion(record, evidence.Claim{Path: "notes.txt", Line: line, Excerpt: excerpt}); !ok {
					t.Errorf("%s the sweep, %s does not support line %d: %s", when, handle, line, reason)
				}
			}
		}
	}
	assertCitationsHold("before")

	reference := r.learn("Late token", token)
	r.learn("Late quoted", quoted)
	r.learn("Late key", key)
	r.service.SweepSessionTree(ctx, "root-1", 1)
	r.reclaim()

	for _, where := range r.copiesOf(token, quoted, `orchard\"late`, first, second) {
		t.Error(where)
	}
	for _, handle := range []string{command, watch} {
		answer, err := recall.NewService(r.store.DB().(db.ReadHandle), r.dataDir).Answer(ctx, recall.Request{
			Query: "handle:" + handle, Caller: recall.Caller{SessionID: "root-1", ProjectID: testdbseed.DefaultProjectID},
		})
		testutil.FailErr(t, "recall "+handle, err)
		// The worker's result of the same handle is in reach too.
		var recalled string
		for _, hit := range answer.Hits {
			recalled += strings.Join(hit.Body, "\n") + "\n"
		}
		if strings.Contains(recalled, token) || !strings.Contains(recalled, reference) || !strings.Contains(recalled, "public closing") {
			t.Errorf("recall of %s does not give the screened result", handle)
		}
	}
	// A masked value that spanned lines leaves the lines after it in place.
	assertCitationsHold("after")
}

func TestSweepReleasesABodyOnlyWhenNoResultHoldsIt(t *testing.T) {
	r := newRecordedResults(t)
	const token = "orchard-shared-token-5e80"
	testdbseed.InsertSession(t, r.store.DB(), "root-2", testdbseed.DefaultProjectID)
	content := jsonText(t, map[string]any{"exit_code": 0, "stdout": token})
	handles := map[string]string{}
	for _, root := range []string{"root-1", "root-2"} {
		handles[root] = r.deliver(root, "command", map[string]any{"command": "show token"}, content)
	}
	shared := r.body("root-1", handles["root-1"])
	if r.body("root-2", handles["root-2"]) != shared {
		t.Fatal("fixture results do not share a body")
	}
	blobs := contentblob.StoreFor(r.dataDir, testdbseed.DefaultProjectID)
	r.learn("Shared token", token)

	r.service.SweepSessionTree(t.Context(), "root-1", 1)
	r.reclaim()
	if r.body("root-1", handles["root-1"]) == shared {
		t.Fatal("the swept result still refers to the unscreened body")
	}
	_, err := contentblob.Read(blobs, shared)
	testutil.FailErr(t, "read the body the other chat still holds", err)

	r.service.SweepSessionTree(t.Context(), "root-2", 1)
	r.reclaim()
	if _, err := contentblob.Read(blobs, shared); !errors.Is(err, contentblob.ErrMissing) {
		t.Fatalf("the unscreened body outlived its last result: %v", err)
	}
}

func TestSweepRetriesAResultItCouldNotRewrite(t *testing.T) {
	r := newRecordedResults(t)
	const token = "orchard-retried-token-07ad"
	address := "https://example.test/settings?key=" + token
	// The search row takes this address from the record, not from the message.
	handle := r.deliver("root-1", "http_request", map[string]any{"method": "GET", "url": address}, jsonText(t, map[string]any{"status": 200, "body": token}))
	if got := r.strings(`SELECT url FROM evidence_index WHERE session_id = 'root-1' AND handle = ? AND url IS NOT NULL`, handle); len(got) == 0 || got[0] != address {
		t.Fatalf("search rows hold %q, want the recorded address", got)
	}
	r.learn("Retried token", token)
	_, err := r.store.DB().ExecContext(t.Context(), `CREATE TRIGGER refuse_rewrite BEFORE UPDATE ON evidence_records BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	testutil.FailErr(t, "refuse rewrites", err)
	r.service.SweepSessionTree(t.Context(), "root-1", 1)
	if got := strings.Join(r.record("root-1", handle).Body, ""); !strings.Contains(got, token) {
		t.Fatal("fixture did not refuse the rewrite")
	}
	message, err := r.store.Transcript.GetMessage(t.Context(), "root-1", "root-1-"+handle)
	testutil.FailErr(t, "read message", err)
	assertManagedMessageScreened(t, message, token)

	_, err = r.store.DB().ExecContext(t.Context(), `DROP TRIGGER refuse_rewrite`)
	testutil.FailErr(t, "allow rewrites", err)
	r.service.SweepSessionTree(t.Context(), "root-1", 2)
	r.reclaim()
	for _, where := range r.copiesOf(token) {
		t.Error(where)
	}
}

// A turn screens its result before recording it, so a value learned between
// the two reaches the recording as plaintext.
func TestAResultIsScreenedAgainAsItIsRecorded(t *testing.T) {
	r := newRecordedResults(t)
	const token = "orchard-known-token-93bc"
	r.learn("Known token", token)
	_, _, err := r.store.Evidence.CommitEvidenceToolResult(t.Context(), "root-1", r.dataDir, "command", map[string]any{"command": "show token"}, jsonText(t, map[string]any{"exit_code": 0, "stdout": token}))
	testutil.FailErr(t, "record result", err)
	observation := deliveredPage(t, "notes-"+token+".txt", token+"\n")
	handle, err := r.store.Evidence.CommitDeliveredSource(t.Context(), "root-1", observation)
	testutil.FailErr(t, "record delivered page", err)
	repeated, err := r.store.Evidence.CommitDeliveredSource(t.Context(), "root-1", observation)
	testutil.FailErr(t, "repeat delivered page", err)
	if repeated != handle {
		t.Fatalf("a repeated delivery recorded %s beside %s", repeated, handle)
	}
	for _, where := range r.copiesOf(token) {
		t.Error(where)
	}
}

// Whichever stream printed a secret, wherever it stands and whenever it becomes
// known, observation_lines never shows it and every other line keeps its number.
func TestAMaskMovesNoLineOfACommandsOutput(t *testing.T) {
	secrets := map[string]string{
		"one line":        "orchard-single-value-8c41",
		"several lines":   "orchard-key-head-8f3a\norchard-key-middle-77d2\norchard-key-tail-c61d",
		"quotes in lines": "orchard \"quoted\\head-19ab\norchard <tail>&-5e02",
	}
	public := []string{"public opening", "public middle", "public closing"}
	for name, secret := range secrets {
		for _, stream := range []string{evidence.StreamStdout, evidence.StreamStderr} {
			for place := range len(public) + 1 {
				for _, knownFirst := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s in %s at %d, known first %t", name, stream, place, knownFirst), func(t *testing.T) {
						r := newRecordedResults(t)
						if knownFirst {
							r.learn("Printed", secret)
						}
						printed := slices.Insert(slices.Clone(public), place, secret)
						streams := map[string]string{evidence.StreamStdout: "plain\n", evidence.StreamStderr: "plain\n"}
						streams[stream] = strings.Join(printed, "\n") + "\n"
						handle := r.deliverProgram(streams[evidence.StreamStdout], streams[evidence.StreamStderr])
						if !knownFirst {
							r.learn("Printed", secret)
							r.service.SweepSessionTree(t.Context(), "root-1", 1)
						}
						want := map[int64]string{}
						for i, line := range textfile.SplitLines(streams[evidence.StreamStdout] + streams[evidence.StreamStderr]) {
							if !strings.Contains(secret, line) {
								want[int64(i+1)] = line
							}
						}
						readers := &recordrelations.Readers{}
						recall.NewService(r.store.DB().(db.ReadHandle), r.dataDir).BindRelations(readers, recall.RelationCaller{
							ProjectID: testdbseed.DefaultProjectID, Topology: recordrelations.Topology{SessionID: "root-1", RootSessionID: "root-1"},
						})
						lines, gaps, err := readers.ObservationLines(t.Context(), recordrelations.Request{Equal: map[string]any{"handle_id": handle}})
						testutil.FailErr(t, "read lines", err)
						if len(gaps) != 0 {
							t.Errorf("gaps = %+v", gaps)
						}
						for _, line := range lines {
							for _, part := range strings.Split(secret, "\n") {
								if strings.Contains(line.Text, part) {
									t.Errorf("line %d shows %q", line.LineNo, part)
								}
							}
							if text, ok := want[line.LineNo]; ok && text != line.Text {
								t.Errorf("line %d = %q, want %q", line.LineNo, line.Text, text)
							}
							delete(want, line.LineNo)
						}
						if len(want) != 0 {
							t.Errorf("no line for %v", want)
						}
					})
				}
			}
		}
	}
}

// deliverProgram records a command's whole outcome and its message.
func (r *recordedResults) deliverProgram(stdout, stderr string) string {
	r.t.Helper()
	exit := 0
	receipt := &wire.CommandProgramReceipt{ID: "program-1", ParentReceiptID: "invocation-1", State: wire.CommandProgramStateCompleted, StatusCode: &exit}
	window := func(stream, text string) wire.CommandProgramOutputWindow {
		return wire.CommandProgramOutputWindow{Stream: stream, TotalLines: textfile.CountLines(text), Complete: true}
	}
	content := jsonText(r.t, map[string]any{
		"program_id": receipt.ID, "state": receipt.State, "status": exit, "stdout": stdout, "stderr": stderr,
		"outputs": []wire.CommandProgramOutputWindow{window(evidence.StreamStdout, stdout), window(evidence.StreamStderr, stderr)},
	})
	handle, err := r.store.Evidence.CommitProgramObservation(r.t.Context(), "root-1", "command", receipt, content)
	testutil.FailErr(r.t, "record outcome", err)
	testutil.FailErr(r.t, "deliver outcome", r.store.Transcript.AppendMessages(r.t.Context(), "root-1", wire.Message{
		ID: "root-1-" + handle, Role: wire.MessageRoleTool, Content: "[" + handle + "]\n" + content, EvidenceHandles: []string{handle},
		ToolResult: &wire.ToolResult{Tool: "command", ToolCallID: "call-" + handle, Outcome: wire.ToolResultOutcomeCompleted},
	}))
	return handle
}
