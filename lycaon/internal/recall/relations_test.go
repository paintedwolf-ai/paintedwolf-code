package recall_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type transcript struct {
	*fixture
	st      *store.Repositories
	readers *recordrelations.Readers
}

func newTranscript(t *testing.T) *transcript {
	t.Helper()
	f := newFixture(t)
	st := store.NewSQL(f.db)
	st.SetDataDir(f.dataDir)
	tr := &transcript{fixture: f, st: st}
	tr.readers = tr.bind(recordrelations.Topology{SessionID: coordinatorSession, ChildWorkerSessions: map[string]string{"w1": workerSession}})
	return tr
}

func (tr *transcript) bind(top recordrelations.Topology) *recordrelations.Readers {
	readers := &recordrelations.Readers{}
	tr.svc.BindRelations(readers, recall.RelationCaller{ProjectID: projectID, Topology: top})
	return readers
}

// deliver records a tool result and appends the message that lists its handle.
func (tr *transcript) deliver(t *testing.T, sessionID, tool, content string) (messageID, handle string) {
	t.Helper()
	handle, patched, err := tr.st.Evidence.CommitEvidenceToolOutput(t.Context(), sessionID, tr.dataDir, tool, map[string]any{"path": "notes.txt"}, evidence.ToolOutput{Body: content}, "", nil)
	testutil.FailErr(t, "record "+tool, err)
	return tr.deliverHandle(t, sessionID, tool, patched, handle), handle
}

// deliverHandle appends a tool message that lists a recorded handle.
func (tr *transcript) deliverHandle(t *testing.T, sessionID, tool, patched, handle string) (messageID string) {
	t.Helper()
	msg := api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierUntrusted, Content: patched,
		ToolResult: &api.ToolResult{Tool: tool, ToolCallID: uuid.NewString(), Content: patched, Outcome: api.ToolResultOutcomeCompleted},
	}
	if handle != "" {
		msg.EvidenceHandles = []string{handle}
	}
	testutil.FailErr(t, "append "+tool, tr.st.Transcript.AppendMessages(t.Context(), sessionID, msg))
	return msg.ID
}

func (tr *transcript) rewind(t *testing.T, anchor string) {
	t.Helper()
	ctx, id := t.Context(), uuid.NewString()
	testutil.FailErr(t, "prepare rewind", tr.st.Rewind.PrepareRewind(ctx, store.RewindOperation{
		ID: id, SessionID: coordinatorSession, AnchorMessageID: anchor, InputDigest: "digest", CheckpointAnchorIDs: []string{anchor},
	}))
	testutil.FailErr(t, "apply rewind", tr.st.Rewind.SetRewindPhase(ctx, id, store.RewindApplying, ""))
	testutil.FailErr(t, "restore files", tr.st.Rewind.SetRewindPhase(ctx, id, store.RewindFilesApplied, ""))
	_, err := tr.st.Rewind.CommitRewind(ctx, id, coordinatorSession, anchor, api.RewindSessionResponse{})
	testutil.FailErr(t, "commit rewind", err)
}

func (tr *transcript) observations(t *testing.T, equal map[string]any) map[string]recordrelations.ObservationsRow {
	t.Helper()
	rows, _, err := tr.readers.Observations(t.Context(), recordrelations.Request{Equal: equal})
	testutil.FailErr(t, "read observations", err)
	out := map[string]recordrelations.ObservationsRow{}
	for _, row := range rows {
		out[row.SessionId+"/"+row.HandleId] = row
	}
	return out
}

func (tr *transcript) lines(t *testing.T, handle string) (text []string, gaps []recordrelations.Incomplete) {
	t.Helper()
	rows, gaps, err := tr.readers.ObservationLines(t.Context(), recordrelations.Request{Equal: map[string]any{"handle_id": handle, "session_id": coordinatorSession}})
	testutil.FailErr(t, "read lines of "+handle, err)
	for i, row := range rows {
		if row.LineNo != int64(i+1) {
			t.Fatalf("%s line %d is numbered %d", handle, i+1, row.LineNo)
		}
		text = append(text, row.Text)
	}
	return text, gaps
}

// Every record a declared tool leaves is reachable from the message that
// delivered it, including the further handles one result is recorded under.
func TestEveryMintedHandleResolvesToItsMessage(t *testing.T) {
	tr := newTranscript(t)
	content, err := json.Marshal(map[string]any{
		"highlights": []any{map[string]any{"path": "notes.txt", "line": 2, "content": "second"}},
		"anchors":    []any{map[string]any{"path": "notes.txt", "line": 3, "excerpt": "third"}},
	})
	testutil.FailErr(t, "marshal content", err)
	minted := map[string]string{}
	extra := 0
	for _, tool := range evidence.ActiveBinding().DeclaredToolNames() {
		before := tr.observations(t, nil)
		messageID, handle := tr.deliver(t, coordinatorSession, tool, string(content))
		for key, row := range tr.observations(t, nil) {
			if _, old := before[key]; old {
				continue
			}
			if row.MessageId == nil || *row.MessageId != messageID || row.Resolution != "available" {
				t.Errorf("%s recorded %s, which does not resolve to its message: %+v", tool, key, row)
			}
			minted[key] = messageID
			if row.HandleId != handle {
				extra++
			}
		}
	}
	if extra == 0 {
		t.Fatal("no tool recorded a further handle; the case is not covered")
	}
	// Control: without the recorded link the further handles lose their message.
	_, err = tr.db.ExecContext(t.Context(), `UPDATE evidence_records SET line_ranges = json_remove(line_ranges, '$.minted_with')`)
	testutil.FailErr(t, "drop links", err)
	lost := 0
	for _, row := range tr.observations(t, nil) {
		if row.Resolution == "unknown" {
			lost++
		}
	}
	if lost != extra {
		t.Errorf("control: %d records lost their message, want %d", lost, extra)
	}
}

// After any history edit a handle taken before returns the same lines, or a
// removal, and is never given to other content.
func TestHandleNamesOneResultAcrossHistoryEdits(t *testing.T) {
	tr := newTranscript(t)
	type taken struct {
		handle, message string
		lines           []string
	}
	var before []taken
	for i := range 4 {
		message, handle := tr.deliver(t, coordinatorSession, "command_output", fmt.Sprintf("result %d\nsecond line\n\nlast of %d\n", i, i))
		text, gaps := tr.lines(t, handle)
		if len(text) != 4 || len(gaps) != 0 {
			t.Fatalf("%s = %q with gaps %v, want its four lines", handle, text, gaps)
		}
		before = append(before, taken{handle, message, text})
	}
	check := func(edit string, removedFrom int) {
		t.Helper()
		rows := tr.observations(t, nil)
		for i, was := range before {
			row := rows[coordinatorSession+"/"+was.handle]
			text, gaps := tr.lines(t, was.handle)
			if i >= removedFrom {
				if row.Resolution != "removed" || row.Complete != 0 || row.Snippet != nil || len(text) != 0 || len(gaps) != 1 {
					t.Errorf("after %s, %s is %+v with lines %q, want a removal", edit, was.handle, row, text)
				}
				continue
			}
			if row.Resolution != "available" || *row.MessageId != was.message || !slices.Equal(text, was.lines) {
				t.Errorf("after %s, %s is %+v with lines %q, want what it named before", edit, was.handle, row, text)
			}
		}
	}
	check("nothing", len(before))

	// A replacement that shortens the message leaves the recorded lines alone.
	messages, err := tr.st.Transcript.GetMessages(t.Context(), coordinatorSession)
	testutil.FailErr(t, "load messages", err)
	shortened := messages[0]
	shortened.Content, shortened.ToolResult.Content = "cut", "cut"
	shortened.CompactedChunk = &api.CompactedChunkMeta{OriginalTokens: 10, CompactedTokens: 1, Kind: "tool_result", Strategy: "clear"}
	_, err = tr.st.Transcript.UpdateMessage(t.Context(), coordinatorSession, shortened.ID, shortened)
	testutil.FailErr(t, "shorten message", err)
	check("a shortened message", len(before))
	rows, gaps, err := tr.readers.Messages(t.Context(), recordrelations.Request{Equal: map[string]any{"message_id": shortened.ID}})
	testutil.FailErr(t, "read shortened message", err)
	if len(rows) != 1 || rows[0].Body != "cut" || rows[0].SourceSeq <= messages[0].Seq || len(gaps) != 1 || gaps[0].Subject != shortened.ID {
		t.Errorf("shortened message = %+v with gaps %v, want its stored text, a new sequence and one gap", rows, gaps)
	}
	if _, gaps, _ = tr.readers.Messages(t.Context(), recordrelations.Request{Columns: map[string]bool{"ord": true}}); len(gaps) != 0 {
		t.Errorf("a read without body reports gaps %v", gaps)
	}

	tr.rewind(t, before[2].message)
	check("a rewind", 2)
	_, next := tr.deliver(t, coordinatorSession, "command_output", "something else\n")
	if slices.ContainsFunc(before, func(was taken) bool { return was.handle == next }) {
		t.Errorf("the next result took the earlier handle %s", next)
	}
	check("a later result", 2)

	// Control: without the mark, a removal cannot be told from a lost link.
	_, err = tr.db.ExecContext(t.Context(), `DELETE FROM evidence_index WHERE tombstoned = 1`)
	testutil.FailErr(t, "drop marks", err)
	if got := tr.observations(t, nil)[coordinatorSession+"/"+before[3].handle].Resolution; got != "unknown" {
		t.Errorf("control: resolution without its mark = %q, want unknown", got)
	}
}

// A query for one handle in several reachable sessions gets the lines of each, its
// own first, when it reads which session each line is from, and is refused otherwise.
func TestLinesNeverMixSessions(t *testing.T) {
	tr := newTranscript(t)
	_, own := tr.deliver(t, coordinatorSession, "command_output", "own\n")
	if text, _ := tr.lines(t, own); !slices.Equal(text, []string{"own"}) {
		t.Fatalf("own lines = %q", text)
	}
	unpinned := recordrelations.Request{Equal: map[string]any{"handle_id": own}}
	if rows, _, err := tr.readers.ObservationLines(t.Context(), unpinned); err != nil || len(rows) != 1 {
		t.Fatalf("a handle in one session = %v, %v, want its line", rows, err)
	}
	_, other := tr.deliver(t, workerSession, "command_output", "worker\n")
	if other != own {
		t.Fatalf("worker handle %s differs from %s; the case is not covered", other, own)
	}
	// Here every column is read.
	rows, _, err := tr.readers.ObservationLines(t.Context(), unpinned)
	testutil.FailErr(t, "read a handle of two sessions", err)
	if len(rows) != 2 || rows[0].SessionId != coordinatorSession || rows[0].Text != "own" || rows[1].SessionId != workerSession || rows[1].Text != "worker" {
		t.Fatalf("lines of two sessions = %v, want the caller's own and then the worker's", rows)
	}
	unnamed := recordrelations.Request{Equal: unpinned.Equal, Columns: map[string]bool{"text": true}}
	_, _, err = tr.readers.ObservationLines(t.Context(), unnamed)
	var missing *recordrelations.FilterRequiredError
	if !errors.As(err, &missing) || missing.Column != "session_id" {
		t.Fatalf("lines that do not say their session = %v, want session_id required", err)
	}
	// A result in a session this caller cannot reach makes nothing ambiguous.
	tr.deliver(t, siblingSession, "command_output", "sibling\n")
	worker := tr.bind(recordrelations.Topology{SessionID: workerSession, WorkerID: "w1", IsWorker: true})
	rows, _, err = worker.ObservationLines(t.Context(), unpinned)
	if err != nil || len(rows) != 1 || rows[0].Text != "worker" {
		t.Fatalf("worker lines = %v, %v, want only its own", rows, err)
	}
}

// A body is stated incomplete when it was cut or its bytes are gone.
func TestUnretainedBodyIsStated(t *testing.T) {
	tr := newTranscript(t)
	_, whole := tr.deliver(t, coordinatorSession, "command_output", "whole\n")
	_, cut := tr.deliver(t, coordinatorSession, "command_output", strings.Repeat("line\n", evidence.EvidenceCaptureBodyCapBytes/5+10))
	_, lost := tr.deliver(t, coordinatorSession, "command_output", "lost\n")
	_, err := tr.db.ExecContext(t.Context(), `UPDATE evidence_records SET content_blob_sha256 = ? WHERE handle = ?`, strings.Repeat("0", 64), lost)
	testutil.FailErr(t, "lose body", err)
	const summary = "summary#1"
	testutil.FailErr(t, "store summary", tr.st.Evidence.UpsertEvidenceRecord(t.Context(), coordinatorSession, evidence.Record{
		Handle: summary, Kind: "summary", SourceTool: "summarize", Body: []string{"the task"},
	}))
	tr.deliverHandle(t, coordinatorSession, "summarize", "the digest", summary)
	want := map[string]bool{whole: true, cut: false, lost: false, summary: false}
	rows := tr.observations(t, nil)
	for handle, complete := range want {
		text, gaps := tr.lines(t, handle)
		row := rows[coordinatorSession+"/"+handle]
		if (row.Complete == 1) != complete || (len(gaps) == 0) != complete || row.LineCount != int64(len(text)) {
			t.Errorf("%s: complete=%d, %d of %d lines, gaps %v; want complete %v", handle, row.Complete, row.LineCount, len(text), gaps, complete)
		}
	}
}

// A join asks for the lines of one result at a time. The chat is read once for
// the statement, so the later results still have their message when it is gone.
func TestOneStatementReadsTheChatOnce(t *testing.T) {
	tr := newTranscript(t)
	var handles []string
	for i := range 5 {
		_, handle := tr.deliver(t, coordinatorSession, "command_output", fmt.Sprintf("result %d\n", i))
		handles = append(handles, handle)
	}
	readable := func(ctx context.Context, handle string) bool {
		t.Helper()
		rows, _, err := tr.readers.ObservationLines(ctx, recordrelations.Request{Equal: map[string]any{"handle_id": handle, "session_id": coordinatorSession}})
		testutil.FailErr(t, "read lines of "+handle, err)
		return len(rows) == 1
	}
	statement := recordrelations.WithStatementScope(t.Context())
	if !readable(statement, handles[0]) {
		t.Fatal("the first result has no line")
	}
	_, err := tr.db.ExecContext(t.Context(), `DELETE FROM messages`)
	testutil.FailErr(t, "drop the chat", err)
	for _, handle := range handles[1:] {
		if !readable(statement, handle) {
			t.Errorf("the statement read the chat again for %s", handle)
		}
	}
	if readable(recordrelations.WithStatementScope(t.Context()), handles[0]) {
		t.Error("a later statement answered from the chat an earlier one read")
	}
}

// message_parts names each call by its own ID, so dropping an unanswered call
// never makes one call read as another.
func TestPartsKeepCallIdentity(t *testing.T) {
	tr := newTranscript(t)
	call := func(id, name string) api.ToolCall {
		return api.ToolCall{ID: id, Name: name, Args: map[string]any{"for": id}}
	}
	msg := api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel, Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted, Content: "working", ToolCalls: []api.ToolCall{call("c1", "read"), call("c2", "grep")},
	}
	testutil.FailErr(t, "append calls", tr.st.Transcript.AppendMessages(t.Context(), coordinatorSession, msg))
	read := func() (string, map[string]string) {
		rows, _, err := tr.readers.MessageParts(t.Context(), recordrelations.Request{Equal: map[string]any{"message_id": msg.ID}})
		testutil.FailErr(t, "read parts", err)
		calls, text := map[string]string{}, ""
		for i, row := range rows {
			if row.PartOrd != int64(i) {
				t.Fatalf("part %d is numbered %d", i, row.PartOrd)
			}
			if row.ToolCallId != nil {
				calls[*row.ToolCallId] = *row.Tool + *row.Arguments
			} else if row.Body != nil {
				text += *row.Body
			}
		}
		return text, calls
	}
	text, before := read()
	if text != "working" || len(before) != 2 {
		t.Fatalf("parts = %q, %v", text, before)
	}
	msg.ToolCalls = msg.ToolCalls[1:]
	_, err := tr.st.Transcript.UpdateMessage(t.Context(), coordinatorSession, msg.ID, msg)
	testutil.FailErr(t, "drop unanswered call", err)
	text, after := read()
	delete(before, "c1")
	if text != "working" || !maps.Equal(before, after) {
		t.Errorf("after the drop, parts = %q, %v, want %v", text, after, before)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// messages holds what recall's history returns, in the same order and with the
// same bodies, and message_parts holds the calls and results of its record form.
func TestMessagesMatchHistory(t *testing.T) {
	tr := newTranscript(t)
	call := api.ToolCall{ID: "call-1", Name: "read", Args: map[string]any{"path": "notes.txt"}}
	testutil.FailErr(t, "append turn", tr.st.Transcript.AppendMessages(t.Context(), coordinatorSession,
		api.Message{ID: uuid.NewString(), Role: api.MessageRoleUser, Content: "read the notes"},
		api.Message{ID: uuid.NewString(), Role: api.MessageRoleAssistant, Content: "reading", ToolCalls: []api.ToolCall{call}},
	))
	tr.deliver(t, coordinatorSession, "read", `{"path":"notes.txt","content":"first\nsecond"}`)
	// An older chat can hold a call that was answered while it still ran.
	running := &api.ToolResult{Tool: "grep", ToolCallID: "call-2", Content: "running", Outcome: api.ToolResultOutcomeCompleted,
		Process: &api.ToolProcessHandle{Handle: "held-1", Running: true}}
	testutil.FailErr(t, "append running call", tr.st.Transcript.AppendMessages(t.Context(), coordinatorSession,
		api.Message{ID: uuid.NewString(), Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call-2", Name: "grep", Args: map[string]any{"pattern": "x"}}}},
		api.Message{ID: uuid.NewString(), Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: "running", ToolResult: running},
	))

	// A worker's report is an internal row that the chat shows; a host kick is not.
	report := strings.Repeat("An observation of the survey.\n", 20) + "END_MARKER"
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{State: string(api.WorkerSummaryStatusComplete), Summary: report})
	testutil.FailErr(t, "append report", tr.st.Transcript.AppendMessages(t.Context(), coordinatorSession,
		api.Message{ID: uuid.NewString(), Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, Content: "host kick"},
		api.Message{ID: "report-1", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, Content: envelope,
			WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-1", Envelope: envelope}},
	))

	history := func(request recall.HistoryRequest) []recall.HistoryEntry {
		t.Helper()
		result, err := tr.svc.Answer(t.Context(), recall.Request{Caller: recall.Caller{SessionID: coordinatorSession, ProjectID: projectID}, History: &request})
		testutil.FailErr(t, "read history", err)
		return result.History.Entries
	}
	rows, gaps, err := tr.readers.Messages(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read messages", err)
	index := history(recall.HistoryRequest{ThroughOrd: rows[len(rows)-1].Ord})
	if len(rows) != 6 || len(index) != len(rows) || len(gaps) != 0 {
		t.Fatalf("messages %d, history %d, gaps %v", len(rows), len(index), gaps)
	}
	if last := rows[len(rows)-1]; last.MessageId != "report-1" || last.Body != report {
		t.Errorf("the last message is %q with %d characters, want the whole report", last.MessageId, len(last.Body))
	}
	if rest := history(recall.HistoryRequest{MessageID: "report-1", Offset: 100}); len(rest) != 1 || rest[0].Content != report[100:] {
		t.Errorf("the report from character 100 = %+v", rest)
	}
	for i, row := range rows {
		if row.MessageId != index[i].MessageID || row.Ord != index[i].Ord || string(row.Role) != index[i].Role || row.SourceSeq != index[i].Seq {
			t.Errorf("message %d = %+v, history %+v", i, row, index[i])
		}
		if text := history(recall.HistoryRequest{MessageID: row.MessageId}); len(text) != 1 || !strings.HasPrefix(row.Body, text[0].Content) || text[0].Runes != utf8.RuneCountInString(row.Body) {
			t.Errorf("body of message %d = %q, history %+v", i, row.Body, text)
		}
		var record struct {
			ToolCalls  []api.ToolCall  `json:"tool_calls"`
			ToolResult *api.ToolResult `json:"tool_result"`
		}
		full := history(recall.HistoryRequest{MessageID: row.MessageId, Format: "record"})
		testutil.FailErr(t, "decode record", json.Unmarshal([]byte(full[0].Content), &record))
		var want, got []string
		if record.ToolResult != nil {
			want = append(want, record.ToolResult.Tool+" "+record.ToolResult.ToolCallID)
		}
		for _, call := range record.ToolCalls {
			want = append(want, call.Name+" "+call.ID)
		}
		parts, _, err := tr.readers.MessageParts(t.Context(), recordrelations.Request{Equal: map[string]any{"message_id": row.MessageId}})
		testutil.FailErr(t, "read parts", err)
		for _, part := range parts {
			if part.ToolCallId != nil {
				got = append(got, deref(part.Tool)+" "+*part.ToolCallId)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("parts of message %d = %q, history record %q", i, got, want)
		}
	}
}

// observations and observation_lines hold what recall answers for each handle
// it indexes. It indexes web results by address alone.
func TestObservationsMatchRecall(t *testing.T) {
	tr := newTranscript(t)
	tr.deliver(t, coordinatorSession, "read", `{"path":"notes.txt","offset":4,"end_line":5,"content":"fourth\nfifth"}`)
	tr.deliver(t, coordinatorSession, "command_output", "built\n\nin 3 seconds")
	tr.deliver(t, workerSession, "git_log", "commit needle")
	rows := tr.observations(t, nil)
	if len(rows) != 3 {
		t.Fatalf("observations = %v, want three", rows)
	}
	for key, row := range rows {
		result := tr.answer(t, coordinator(), "handle:"+row.HandleId, recall.WidenDefault)
		i := slices.IndexFunc(result.Hits, func(hit recall.Hit) bool { return hit.SessionID == row.SessionId && hit.Handle == row.HandleId })
		if i < 0 {
			t.Errorf("recall has no %s: %+v", key, result)
			continue
		}
		hit := result.Hits[i]
		type fields struct {
			kind, tool, path, url, agent, trust string
			line, end                           int64
			untrusted                           bool
		}
		number := func(n *int64) int64 {
			if n == nil {
				return 0
			}
			return *n
		}
		got := fields{row.Kind, row.Tool, deref(row.Path), deref(row.Url), deref(row.AgentType), deref(row.Trust), number(row.Line), number(row.EndLine), row.Untrusted != 0}
		want := fields{hit.Kind, hit.Tool, hit.Path, hit.URL, hit.AgentType, hit.Trust, int64(hit.Line), int64(hit.EndLine), hit.Untrusted}
		if got != want {
			t.Errorf("%s = %+v, recall %+v", key, got, want)
		}
		lines, _, err := tr.readers.ObservationLines(t.Context(), recordrelations.Request{Equal: map[string]any{"handle_id": row.HandleId, "session_id": row.SessionId}})
		testutil.FailErr(t, "read lines of "+key, err)
		var text []string
		for _, line := range lines {
			text = append(text, line.Text)
		}
		if strings.Join(text, "\n") != strings.Join(hit.Body, "\n") {
			t.Errorf("%s reads %q, recall %q", key, text, hit.Body)
		}
	}
}

// What a program or another session's result records on the side lives and goes
// with the call that made it.
func TestSideRecordsFollowTheirCall(t *testing.T) {
	tr := newTranscript(t)
	anchor := api.Message{ID: uuid.NewString(), Role: api.MessageRoleUser, Content: "fetch"}
	testutil.FailErr(t, "append prompt", tr.st.Transcript.AppendMessages(t.Context(), coordinatorSession, anchor))
	_, workerHandle := tr.deliver(t, workerSession, "read", `{"path":"notes.txt","content":"first"}`)
	record := func(prov evidence.ProgramHTTPProvenance) string {
		t.Helper()
		handle, err := tr.st.Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: coordinatorSession}, prov)
		testutil.FailErr(t, "record provenance", err)
		return coordinatorSession + "/" + handle
	}
	program := record(evidence.ProgramHTTPProvenance{ProgramID: "program-1", ObservedURLs: []string{"https://example.com/a"}})
	shared := record(evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{File: evidence.FileInRoot("app", "notes.txt"), URLs: []string{"https://example.com/shared"}}}, Origin: evidence.Origin{SessionID: workerSession, Handle: workerHandle}})
	undelivered := record(evidence.ProgramHTTPProvenance{ProgramID: "program-2", ObservedURLs: []string{"https://example.com/b"}})
	testutil.FailErr(t, "append program result", tr.st.Transcript.AppendMessages(t.Context(), coordinatorSession, api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: "done",
		ToolResult: &api.ToolResult{Tool: "command", ToolCallID: uuid.NewString(), Content: "done", Outcome: api.ToolResultOutcomeCompleted,
			CommandProgram: &api.CommandProgramReceipt{ID: "program-1", State: api.CommandProgramStateCompleted}},
	}))
	expect := func(when string, want map[string]string) {
		t.Helper()
		rows := tr.observations(t, nil)
		for key, resolution := range want {
			if rows[key].Resolution != resolution {
				t.Errorf("%s %s = %q, want %q", when, key, rows[key].Resolution, resolution)
			}
		}
	}
	expect("delivered", map[string]string{program: "available", shared: "available", undelivered: "unknown"})
	tr.rewind(t, anchor.ID)
	expect("rewound", map[string]string{program: "removed", shared: "available", undelivered: "unknown"})
}

// A result two messages list stays while one of them does.
func TestRewindKeepsAResultAnEarlierMessageLists(t *testing.T) {
	tr := newTranscript(t)
	_, shared := tr.deliver(t, coordinatorSession, "command_output", "shared\n")
	anchor := tr.deliverHandle(t, coordinatorSession, "command_output", "shown again", shared)
	_, later := tr.deliver(t, coordinatorSession, "command_output", "later\n")
	tr.rewind(t, anchor)
	rows := tr.observations(t, nil)
	for handle, want := range map[string]string{shared: "available", later: "removed"} {
		if got := rows[coordinatorSession+"/"+handle].Resolution; got != want {
			t.Errorf("%s = %q, want %q", handle, got, want)
		}
		hits := tr.answer(t, coordinator(), "handle:"+handle, recall.WidenDefault).Hits
		if found := len(hits) > 0; found != (want == "available") {
			t.Errorf("recall finds %s: %v, but it is %s", handle, found, want)
		}
	}
}

// Every result a scope lists can be read with the same scope, and a worker is
// held to its own session by either relation.
func TestLinesReachWhatObservationsList(t *testing.T) {
	tr := newTranscript(t)
	testdbseed.InsertSession(t, tr.db, "other-chat", projectID)
	tr.deliver(t, coordinatorSession, "read", `{"path":"notes.txt","content":"mine"}`)
	tr.deliver(t, workerSession, "read", `{"path":"notes.txt","content":"worker"}`)
	tr.deliver(t, "other-chat", "read", `{"path":"notes.txt","content":"other"}`)
	for scope, want := range map[string]int{"session": 1, "subtree": 2, "project": 3, "all": 3} {
		listed := tr.observations(t, map[string]any{"scope": scope})
		if len(listed) != want {
			t.Errorf("scope %s lists %d results, want %d", scope, len(listed), want)
		}
		for key, row := range listed {
			lines, _, err := tr.readers.ObservationLines(t.Context(), recordrelations.Request{Equal: map[string]any{
				"handle_id": row.HandleId, "session_id": row.SessionId, "scope": scope,
			}})
			testutil.FailErr(t, "read lines of "+key, err)
			if len(lines) == 0 {
				t.Errorf("scope %s lists %s without lines", scope, key)
			}
		}
	}
	// Control: the default scope does not reach the other chat.
	lines, _, err := tr.readers.ObservationLines(t.Context(), recordrelations.Request{Equal: map[string]any{"handle_id": "read#1", "session_id": "other-chat"}})
	testutil.FailErr(t, "read other chat by default", err)
	if len(lines) != 0 {
		t.Error("the default scope read another chat")
	}
}

// A v1.0.2 store has no link from a further handle to its message, so such a
// record says that nothing is known, while a delivered one still resolves.
func TestReleasedRecordsWithoutALinkReadAsUnknown(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	testutil.FailErr(t, "upgrade released store", db.UpgradeStaged(t.Context(), path))
	opened := testdbfixture.OpenPath(t, path)
	var session, project string
	testutil.FailErr(t, "find released record", opened.QueryRowContext(t.Context(),
		`SELECT session_id, project_id FROM evidence_records WHERE handle = 'read#1'`).Scan(&session, &project))
	// The release stored a further handle as a record of the same layout.
	_, err = opened.ExecContext(t.Context(), `INSERT INTO evidence_records (session_id, project_id, handle, kind, ordinal, line_ranges, fidelity, source_tool)
		SELECT session_id, project_id, 'read#2', kind, 2, line_ranges, fidelity, source_tool FROM evidence_records WHERE handle = 'read#1'`)
	testutil.FailErr(t, "store further handle", err)

	readers := &recordrelations.Readers{}
	recall.NewService(opened, filepath.Dir(path)).BindRelations(readers, recall.RelationCaller{ProjectID: project, Topology: recordrelations.Topology{SessionID: session}})
	rows, _, err := readers.Observations(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read observations", err)
	got := map[string]string{}
	for _, row := range rows {
		got[row.HandleId] = row.Resolution
	}
	if want := map[string]string{"read#1": "available", "read#2": "unknown"}; !maps.Equal(got, want) {
		t.Errorf("released results = %v, want %v", got, want)
	}
}

// An answer that leaves out what the reader may not see says so, and says the
// same whatever it left out. One that lacks nothing for that reason does not.
func TestAnswersSayWhatFoldersWithheld(t *testing.T) {
	tr := newTranscript(t)
	const open, closed = "folder-open", "folder-closed"
	record := func(root, others string) string {
		t.Helper()
		_, handle := tr.deliver(t, coordinatorSession, "command_output", "a line\n")
		_, err := tr.db.ExecContext(t.Context(), `UPDATE evidence_records SET root_id = ?, marks_untrusted = 1, line_ranges = json_set(line_ranges, '$.path_roots', json(?)) WHERE handle = ?`, root, others, handle)
		testutil.FailErr(t, "place "+handle, err)
		return handle
	}
	seen := record(open, `{}`)
	bind := func(roots ...string) *recordrelations.Readers {
		visible := map[string]bool{}
		for _, root := range roots {
			visible[root] = true
		}
		return tr.bind(recordrelations.Topology{SessionID: coordinatorSession, VisibleRoots: visible})
	}
	read := func(readers *recordrelations.Readers, rel recordrelations.Name, equal map[string]any, columns ...string) (rows int, untrusted bool, gaps []recordrelations.CoverageEntry) {
		t.Helper()
		req := recordrelations.Request{Equal: equal, Columns: map[string]bool{}}
		for _, column := range columns {
			req.Columns[column] = true
		}
		got, gaps, err := readers.ReadRows(t.Context(), rel, req)
		testutil.FailErr(t, "read "+string(rel), err)
		return len(got), slices.ContainsFunc(got, func(row recordrelations.ReadRow) bool { return row.Untrusted }), gaps
	}
	withheld := func(rel recordrelations.Name) []recordrelations.CoverageEntry {
		return []recordrelations.CoverageEntry{{Relation: rel, Reason: recordrelations.ReasonWithheld, Subject: string(rel), Count: 1}}
	}
	limited := bind(open)
	if rows, untrusted, gaps := read(limited, recordrelations.Observations, nil, "handle_id", "snippet"); rows != 1 || !untrusted || len(gaps) != 0 {
		t.Errorf("nothing hidden: %d rows, untrusted %v, gaps %v; want one untrusted row and no gap", rows, untrusted, gaps)
	}
	mixed := record(open, `{"other.txt":["`+closed+`"]}`)
	if rows, _, gaps := read(limited, recordrelations.Observations, nil, "handle_id"); rows != 2 || len(gaps) != 0 {
		t.Errorf("a hidden body nobody asked for: %d rows, gaps %v; want two and no gap", rows, gaps)
	}
	if rows, _, gaps := read(limited, recordrelations.Observations, map[string]any{"handle_id": mixed}, "snippet"); rows != 1 || !slices.Equal(gaps, withheld(recordrelations.Observations)) {
		t.Errorf("a hidden body: %d rows, gaps %v; want its row and one withheld gap", rows, gaps)
	}
	hidden := record(closed, `{}`)
	for range 2 {
		if rows, _, gaps := read(limited, recordrelations.Observations, nil, "handle_id"); rows != 2 || !slices.Equal(gaps, withheld(recordrelations.Observations)) {
			t.Errorf("hidden results: %d rows, gaps %v; want two and one withheld gap", rows, gaps)
		}
		record(closed, `{}`)
	}
	for handle, lines := range map[string]int{seen: 1, mixed: 0, hidden: 0} {
		want := withheld(recordrelations.ObservationLines)
		if lines > 0 {
			want = nil
		}
		if rows, _, gaps := read(limited, recordrelations.ObservationLines, map[string]any{"handle_id": handle}, "text"); rows != lines || !slices.Equal(gaps, want) {
			t.Errorf("lines of %s: %d with gaps %v, want %d with %v", handle, rows, gaps, lines, want)
		}
	}
	// Control: who sees both folders lacks nothing.
	if rows, _, gaps := read(bind(open, closed), recordrelations.Observations, nil, "handle_id", "snippet"); rows != 5 || len(gaps) != 0 {
		t.Errorf("both folders visible: %d rows, gaps %v; want five and no gap", rows, gaps)
	}
}

// Without a project, asking for the project's results asks for no other chat's.
func TestProjectScopeWithoutAProjectStaysInTheChat(t *testing.T) {
	tr := newTranscript(t)
	testdbseed.InsertSession(t, tr.db, "other-chat", projectID)
	tr.deliver(t, coordinatorSession, "read", `{"path":"notes.txt","content":"mine"}`)
	tr.deliver(t, "other-chat", "read", `{"path":"notes.txt","content":"other"}`)
	for project, want := range map[string]int{"": 1, projectID: 2} {
		readers := &recordrelations.Readers{}
		tr.svc.BindRelations(readers, recall.RelationCaller{ProjectID: project, Topology: recordrelations.Topology{SessionID: coordinatorSession}})
		rows, _, err := readers.Observations(t.Context(), recordrelations.Request{Equal: map[string]any{"scope": "project"}})
		testutil.FailErr(t, "read observations", err)
		hits := tr.answer(t, recall.Caller{SessionID: coordinatorSession, ProjectID: project}, "handle:read#1", recall.WidenProject).Hits
		if len(rows) != want || len(hits) != want {
			t.Errorf("project %q: %d observations and %d recalled, want %d", project, len(rows), len(hits), want)
		}
	}
}
