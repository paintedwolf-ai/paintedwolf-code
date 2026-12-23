package recall_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/store"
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
	handle, patched, err := tr.st.Evidence.CommitEvidenceToolResult(t.Context(), sessionID, tr.dataDir, tool, map[string]any{"path": "notes.txt"}, content)
	testutil.FailErr(t, "record "+tool, err)
	msg := api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierUntrusted, Content: patched,
		ToolResult: &api.ToolResult{Tool: tool, ToolCallID: uuid.NewString(), Content: patched, Outcome: api.ToolResultOutcomeCompleted},
	}
	if handle != "" {
		msg.EvidenceHandles = []string{handle}
	}
	testutil.FailErr(t, "append "+tool, tr.st.Transcript.AppendMessages(t.Context(), sessionID, msg))
	return msg.ID, handle
}

func (tr *transcript) rewind(t *testing.T, anchor string) {
	t.Helper()
	ctx, id := t.Context(), uuid.NewString()
	testutil.FailErr(t, "prepare rewind", tr.st.Rewind.PrepareRewind(ctx, store.RewindOperation{
		ID: id, SessionID: coordinatorSession, AnchorMessageID: anchor, InputDigest: "digest", ProjectDir: "/project", CheckpointAnchorIDs: []string{anchor},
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
		message, handle := tr.deliver(t, coordinatorSession, "fetch_url", fmt.Sprintf("result %d\nsecond line\n\nlast of %d\n", i, i))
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
	_, next := tr.deliver(t, coordinatorSession, "fetch_url", "something else\n")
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

// One handle in several reachable sessions is refused until the session is named.
func TestLinesNeverMixSessions(t *testing.T) {
	tr := newTranscript(t)
	_, own := tr.deliver(t, coordinatorSession, "fetch_url", "own\n")
	if text, _ := tr.lines(t, own); !slices.Equal(text, []string{"own"}) {
		t.Fatalf("own lines = %q", text)
	}
	unpinned := recordrelations.Request{Equal: map[string]any{"handle_id": own}}
	if rows, _, err := tr.readers.ObservationLines(t.Context(), unpinned); err != nil || len(rows) != 1 {
		t.Fatalf("a handle in one session = %v, %v, want its line", rows, err)
	}
	_, other := tr.deliver(t, workerSession, "fetch_url", "worker\n")
	if other != own {
		t.Fatalf("worker handle %s differs from %s; the case is not covered", other, own)
	}
	_, _, err := tr.readers.ObservationLines(t.Context(), unpinned)
	var missing *recordrelations.FilterRequiredError
	if !errors.As(err, &missing) || missing.Column != "session_id" {
		t.Fatalf("a handle in two sessions = %v, want session_id required", err)
	}
	// A result in a session this caller cannot reach makes nothing ambiguous.
	tr.deliver(t, siblingSession, "fetch_url", "sibling\n")
	worker := tr.bind(recordrelations.Topology{SessionID: workerSession, WorkerID: "w1", IsWorker: true})
	rows, _, err := worker.ObservationLines(t.Context(), unpinned)
	if err != nil || len(rows) != 1 || rows[0].Text != "worker" {
		t.Fatalf("worker lines = %v, %v, want only its own", rows, err)
	}
}

// A body is stated incomplete when it was cut or its bytes are gone.
func TestUnretainedBodyIsStated(t *testing.T) {
	tr := newTranscript(t)
	_, whole := tr.deliver(t, coordinatorSession, "fetch_url", "whole\n")
	_, cut := tr.deliver(t, coordinatorSession, "fetch_url", strings.Repeat("line\n", evidence.EvidenceCaptureBodyCapBytes/5+10))
	_, lost := tr.deliver(t, coordinatorSession, "fetch_url", "lost\n")
	_, err := tr.db.ExecContext(t.Context(), `UPDATE evidence_records SET content_blob_sha256 = ? WHERE handle = ?`, strings.Repeat("0", 64), lost)
	testutil.FailErr(t, "lose body", err)
	want := map[string]bool{whole: true, cut: false, lost: false}
	rows := tr.observations(t, nil)
	for handle, complete := range want {
		text, gaps := tr.lines(t, handle)
		row := rows[coordinatorSession+"/"+handle]
		if (row.Complete == 1) != complete || (len(gaps) == 0) != complete || row.LineCount != int64(len(text)) {
			t.Errorf("%s: complete=%d, %d of %d lines, gaps %v; want complete %v", handle, row.Complete, row.LineCount, len(text), gaps, complete)
		}
	}
}

// A result that covers a hidden root gives no text, and its row says only that
// it is incomplete.
func TestHiddenRootWithholdsBody(t *testing.T) {
	tr := newTranscript(t)
	_, handle := tr.deliver(t, coordinatorSession, "fetch_url", "shown and hidden\n")
	_, err := tr.db.ExecContext(t.Context(), `UPDATE evidence_records SET root_id = 'shown', path = 'a.go',
		line_ranges = json_set(line_ranges, '$.path_roots', json('{"secret/b.go":"hidden"}')) WHERE handle = ?`, handle)
	testutil.FailErr(t, "place result in two roots", err)
	read := func(roots map[string]bool) (recordrelations.ObservationsRow, []string) {
		tr.readers = tr.bind(recordrelations.Topology{SessionID: coordinatorSession, VisibleRoots: roots})
		text, _ := tr.lines(t, handle)
		return tr.observations(t, nil)[coordinatorSession+"/"+handle], text
	}
	row, text := read(map[string]bool{"shown": true})
	raw, err := json.Marshal(row)
	testutil.FailErr(t, "marshal row", err)
	if len(text) != 0 || row.Complete != 0 || row.Snippet != nil || strings.Contains(string(raw), "hidden") || strings.Contains(string(raw), "secret") {
		t.Errorf("a partly hidden result gave %s with lines %q", raw, text)
	}
	// Control: with both roots visible the same read returns the text.
	if row, text = read(map[string]bool{"shown": true, "hidden": true}); len(text) != 1 || row.Complete != 1 {
		t.Errorf("control: a visible result gave %+v with lines %q", row, text)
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
