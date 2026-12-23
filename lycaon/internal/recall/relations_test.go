package recall_test

import (
	"cmp"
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
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/store"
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
		message, handle := tr.deliver(t, coordinatorSession, "command", fmt.Sprintf("result %d\nsecond line\n\nlast of %d\n", i, i))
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
	_, next := tr.deliver(t, coordinatorSession, "command", "something else\n")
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
	_, own := tr.deliver(t, coordinatorSession, "command", "own\n")
	if text, _ := tr.lines(t, own); !slices.Equal(text, []string{"own"}) {
		t.Fatalf("own lines = %q", text)
	}
	unpinned := recordrelations.Request{Equal: map[string]any{"handle_id": own}}
	if rows, _, err := tr.readers.ObservationLines(t.Context(), unpinned); err != nil || len(rows) != 1 {
		t.Fatalf("a handle in one session = %v, %v, want its line", rows, err)
	}
	_, other := tr.deliver(t, workerSession, "command", "worker\n")
	if other != own {
		t.Fatalf("worker handle %s differs from %s; the case is not covered", other, own)
	}
	_, _, err := tr.readers.ObservationLines(t.Context(), unpinned)
	var missing *recordrelations.FilterRequiredError
	if !errors.As(err, &missing) || missing.Column != "session_id" {
		t.Fatalf("a handle in two sessions = %v, want session_id required", err)
	}
	// A result in a session this caller cannot reach makes nothing ambiguous.
	tr.deliver(t, siblingSession, "command", "sibling\n")
	worker := tr.bind(recordrelations.Topology{SessionID: workerSession, WorkerID: "w1", IsWorker: true})
	rows, _, err := worker.ObservationLines(t.Context(), unpinned)
	if err != nil || len(rows) != 1 || rows[0].Text != "worker" {
		t.Fatalf("worker lines = %v, %v, want only its own", rows, err)
	}
}

// A body is stated incomplete when it was cut or its bytes are gone.
func TestUnretainedBodyIsStated(t *testing.T) {
	tr := newTranscript(t)
	_, whole := tr.deliver(t, coordinatorSession, "command", "whole\n")
	_, cut := tr.deliver(t, coordinatorSession, "command", strings.Repeat("line\n", evidence.EvidenceCaptureBodyCapBytes/5+10))
	_, lost := tr.deliver(t, coordinatorSession, "command", "lost\n")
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
	_, handle := tr.deliver(t, coordinatorSession, "command", "shown and hidden\n")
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
	// Seen from the other folder alone, the result is not listed at all.
	other := recordrelations.Topology{SessionID: coordinatorSession, VisibleRoots: map[string]bool{"hidden": true}}
	rows, _, err := tr.bind(other).ReadRows(t.Context(), recordrelations.Observations, recordrelations.Request{Equal: map[string]any{}})
	testutil.FailErr(t, "read from the other folder", err)
	if seen := (recordrelations.Reach{Topology: other}).FilterReadRows(recordrelations.Observations, rows, ""); len(seen) != 0 {
		t.Errorf("the other folder lists %v", seen)
	}
	if _, text = read(map[string]bool{"hidden": true}); len(text) != 0 {
		t.Errorf("the other folder reads %q", text)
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

func heldStart(handle, sessionID string) processruns.Start {
	return processruns.Start{
		Handle: handle, SessionID: sessionID, Kind: processruns.KindHeldCall, Tool: "grep",
		Command: "grep", StartedAt: time.Now(), Running: true,
	}
}

func processStore(tr *transcript, boot string) *processruns.Store {
	return processruns.New(tr.db, boot, func(_ context.Context, start processruns.Start) string { return start.Command })
}

func (tr *transcript) held(t *testing.T, readers *recordrelations.Readers) (map[string]recordrelations.HeldCallsRow, []recordrelations.Incomplete) {
	t.Helper()
	rows, gaps, err := readers.HeldCalls(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read held calls", err)
	out := map[string]recordrelations.HeldCallsRow{}
	for _, row := range rows {
		out[row.HeldId] = row
	}
	return out, gaps
}

func start(t *testing.T, runs *processruns.Store, handle, sessionID string) processruns.Run {
	t.Helper()
	run, err := runs.Start(t.Context(), heldStart(handle, sessionID))
	testutil.FailErr(t, "start "+handle, err)
	return run
}

func end(t *testing.T, runs *processruns.Store, run processruns.Run, end processruns.End) {
	t.Helper()
	end.At = time.Now()
	_, err := runs.End(t.Context(), run, end)
	testutil.FailErr(t, "end "+run.Handle, err)
}

// A held call's state, its report and the body of its result come from the
// records of its start, its end and the result it left.
func TestHeldCallsNameTheirRecordedResult(t *testing.T) {
	tr := newTranscript(t)
	runs := processStore(tr, "boot-1")
	const body = "notes.txt:1:first\nnotes.txt:2:second"

	start(t, runs, "held-running", coordinatorSession)
	stopped := start(t, runs, "held-stopped", coordinatorSession)
	end(t, runs, stopped, processruns.Stopped(processruns.ReasonStoppedByAgent))
	refused := start(t, runs, "held-refused", coordinatorSession)
	refusal := processruns.Exited(false)
	refusal.RejectionCodes = []string{"SURVEY_GLOB_INVALID"}
	end(t, runs, refused, refusal)
	done := start(t, runs, "held-done", coordinatorSession)
	result, err := tr.st.Evidence.CommitHeldToolResult(t.Context(), coordinatorSession, tr.dataDir, "grep", map[string]any{"path": "notes.txt"}, body, "held-done")
	testutil.FailErr(t, "record held result", err)
	if row, _ := tr.held(t, tr.readers); row["held-done"].State != "running" || row["held-done"].ResultHandle != nil {
		t.Errorf("a call whose end is not recorded reads as %+v", row["held-done"])
	}
	if len(tr.observations(t, map[string]any{"handle_id": result})) != 0 {
		t.Error("the result was readable before its call ended")
	}
	end(t, runs, done, processruns.Exited(true))
	start(t, runs, "held-worker", workerSession)
	late := start(t, runs, "held-late", coordinatorSession)
	beaten := processruns.Exited(false)
	beaten.Reason = processruns.ReasonStoppedByAgent
	end(t, runs, late, beaten)

	rows, gaps := tr.held(t, tr.readers)
	got := map[string]string{}
	for id, row := range rows {
		got[id] = fmt.Sprint(row.State, " ", deref(row.Outcome), " ", deref(row.RejectionCodes), " ", row.Stopped, " ", row.SettledAt != nil, " ", deref(row.ResultHandle))
	}
	want := map[string]string{
		"held-running": "running   0 false ",
		"held-stopped": "stopped canceled  1 true ",
		"held-refused": `settled failed ["SURVEY_GLOB_INVALID"] 0 true `,
		"held-late":    "settled failed  1 true ",
		"held-done":    "settled succeeded  0 true " + result,
	}
	if !maps.Equal(got, want) || len(gaps) != 0 {
		t.Errorf("held calls = %q, gaps %v, want %q", got, gaps, want)
	}
	if text, gaps := tr.lines(t, result); strings.Join(text, "\n") != body || len(gaps) != 0 {
		t.Errorf("the named result reads %q with gaps %v, want %q", text, gaps, body)
	}
	observed := tr.observations(t, map[string]any{"handle_id": result})[coordinatorSession+"/"+result]
	if observed.Status != string(api.ToolResultOutcomeCompleted) || observed.CreatedAt != *rows["held-done"].SettledAt {
		t.Errorf("recorded result = %+v, want the call's end", observed)
	}

	// The body is authorized on its own: another reader of the session sees the
	// state and no body.
	_, err = tr.db.ExecContext(t.Context(), `UPDATE evidence_records SET root_id = 'hidden' WHERE handle = ?`, result)
	testutil.FailErr(t, "move result to a hidden root", err)
	narrow := tr.bind(recordrelations.Topology{SessionID: coordinatorSession, VisibleRoots: map[string]bool{"seen": true}})
	rows, gaps = tr.held(t, narrow)
	if row := rows["held-done"]; row.State != "settled" || deref(row.Outcome) != "succeeded" || row.ResultHandle != nil || len(gaps) != 1 {
		t.Errorf("state without the body = %+v, gaps %v", row, gaps)
	}
	lines, _, err := narrow.ObservationLines(t.Context(), recordrelations.Request{Equal: map[string]any{"handle_id": result, "session_id": coordinatorSession}})
	testutil.FailErr(t, "read hidden lines", err)
	if len(lines) != 0 {
		t.Error("a hidden root's body was returned")
	}

	// Control: without its record the finished call reports the missing result.
	_, err = tr.db.ExecContext(t.Context(), `DELETE FROM evidence_records WHERE handle = ?`, result)
	testutil.FailErr(t, "drop result", err)
	if _, gaps = tr.held(t, tr.readers); len(gaps) != 1 || gaps[0].Subject != "held-done" {
		t.Errorf("control: gaps = %v", gaps)
	}
}

// What a held call settled with is kept by its record alone, so its lines hold
// all of it, and excerpts verify against the same part as for a delivered result.
func TestHeldResultKeepsItsWholeText(t *testing.T) {
	tr := newTranscript(t)
	runs := processStore(tr, "boot-1")
	content := map[string]string{"summarize": `{"task":"the task","digest":"the digest"}`}
	checked, unkept := 0, 0
	for i, tool := range evidence.ActiveBinding().DeclaredToolNames() {
		text := cmp.Or(content[tool], "first\n\nlast")
		_, delivered := tr.deliver(t, workerSession, tool, text)
		held := fmt.Sprint("held-", i)
		run := start(t, runs, held, coordinatorSession)
		handle, err := tr.st.Evidence.CommitHeldToolResult(t.Context(), coordinatorSession, tr.dataDir, tool, map[string]any{"path": "notes.txt"}, text, held)
		testutil.FailErr(t, "record held "+tool, err)
		if handle == "" {
			continue
		}
		end(t, runs, run, processruns.Exited(true))
		checked++
		if lines, gaps := tr.lines(t, handle); strings.Join(lines, "\n") != text || len(gaps) != 0 {
			t.Errorf("held %s reads %q with gaps %v, want %q", tool, lines, gaps, text)
		}
		cited := func(session, handle string) []string {
			ledger, err := tr.st.Evidence.LoadLedger(t.Context(), session)
			testutil.FailErr(t, "load ledger", err)
			return ledger.Handles[handle].Body
		}
		want := cited(workerSession, delivered)
		if got := cited(coordinatorSession, handle); !slices.Equal(got, want) {
			t.Errorf("held %s verifies excerpts against %q, a delivered one against %q", tool, got, want)
		}
		if strings.Join(want, "\n") != text {
			unkept++
			// Control: a delivered record that keeps only a part says so.
			if row := tr.observations(t, nil)[workerSession+"/"+delivered]; row.Complete != 0 {
				t.Errorf("a delivered %s keeps %q and reads as complete", tool, want)
			}
		}
	}
	if checked == 0 || unkept == 0 {
		t.Fatalf("checked %d tools, %d of which keep only a part; the case is not covered", checked, unkept)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// A read neither waits for a running call nor ends it, and a restart loses the
// call once.
func TestHeldCallIsLostOnce(t *testing.T) {
	tr := newTranscript(t)
	first := processStore(tr, "boot-1")
	run := start(t, first, "held-open", coordinatorSession)
	for range 2 {
		if rows, _ := tr.held(t, tr.readers); rows["held-open"].State != "running" {
			t.Fatalf("running call = %+v", rows["held-open"])
		}
	}
	var settled string
	for boot := 2; boot <= 3; boot++ {
		testutil.FailErr(t, "restart", processStore(tr, fmt.Sprint("boot-", boot)).RecoverLost(t.Context()))
		rows, _ := tr.held(t, tr.readers)
		row := rows["held-open"]
		if row.State != "lost" || deref(row.Outcome) != "lost" || row.ResultHandle != nil || row.SettledAt == nil {
			t.Fatalf("after boot %d = %+v", boot, row)
		}
		if settled != "" && *row.SettledAt != settled {
			t.Errorf("boot %d ended the call again", boot)
		}
		settled = *row.SettledAt
	}
	end(t, first, run, processruns.Exited(true))
	if rows, _ := tr.held(t, tr.readers); rows["held-open"].State != "lost" {
		t.Errorf("a late report changed the lost call: %+v", rows["held-open"])
	}
}

// Removing the message that holds the call removes the result it left.
func TestRewindRemovesHeldResult(t *testing.T) {
	tr := newTranscript(t)
	runs := processStore(tr, "boot-1")
	anchor := api.Message{ID: uuid.NewString(), Role: api.MessageRoleUser, Content: "look"}
	testutil.FailErr(t, "append prompt", tr.st.Transcript.AppendMessages(t.Context(), coordinatorSession, anchor))
	run := start(t, runs, "held-rewound", coordinatorSession)
	testutil.FailErr(t, "append call", tr.st.Transcript.AppendMessages(t.Context(), coordinatorSession, api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: "running",
		ToolResult: &api.ToolResult{Tool: "grep", ToolCallID: uuid.NewString(), Content: "running", Outcome: api.ToolResultOutcomeCompleted,
			Process: &api.ToolProcessHandle{Handle: "held-rewound", Running: true}},
	}))
	result, err := tr.st.Evidence.CommitHeldToolResult(t.Context(), coordinatorSession, tr.dataDir, "grep", map[string]any{"path": "notes.txt"}, "notes.txt:1:first", "held-rewound")
	testutil.FailErr(t, "record held result", err)
	end(t, runs, run, processruns.Exited(true))
	key := coordinatorSession + "/" + result
	if row := tr.observations(t, nil)[key]; row.Resolution != "available" {
		t.Fatalf("before the rewind = %+v", row)
	}
	tr.rewind(t, anchor.ID)
	if row := tr.observations(t, nil)[key]; row.Resolution != "removed" || row.Complete != 0 {
		t.Errorf("after the rewind = %+v", row)
	}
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

	history := func(request recall.HistoryRequest) []recall.HistoryEntry {
		t.Helper()
		result, err := tr.svc.Answer(t.Context(), recall.Request{Caller: recall.Caller{SessionID: coordinatorSession, ProjectID: projectID}, History: &request})
		testutil.FailErr(t, "read history", err)
		return result.History.Entries
	}
	rows, gaps, err := tr.readers.Messages(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read messages", err)
	index := history(recall.HistoryRequest{ThroughOrd: rows[len(rows)-1].Ord})
	if len(rows) != 3 || len(index) != len(rows) || len(gaps) != 0 {
		t.Fatalf("messages %d, history %d, gaps %v", len(rows), len(index), gaps)
	}
	for i, row := range rows {
		if row.MessageId != index[i].MessageID || row.Ord != index[i].Ord || row.Role != index[i].Role || row.SourceSeq != index[i].Seq {
			t.Errorf("message %d = %+v, history %+v", i, row, index[i])
		}
		if text := history(recall.HistoryRequest{MessageID: row.MessageId}); len(text) != 1 || text[0].Content != row.Body {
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

// observations and observation_lines hold what recall answers for each handle.
func TestObservationsMatchRecall(t *testing.T) {
	tr := newTranscript(t)
	tr.deliver(t, coordinatorSession, "read", `{"path":"notes.txt","offset":4,"end_line":5,"content":"fourth\nfifth"}`)
	tr.deliver(t, coordinatorSession, "command", "built\n\nin 3 seconds")
	tr.deliver(t, workerSession, "fetch_url", "https://example.com/a says needle")
	tr.deliver(t, workerSession, "git_log", "commit needle")
	rows := tr.observations(t, nil)
	if len(rows) != 4 {
		t.Fatalf("observations = %v, want four", rows)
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
		handle, err := tr.st.Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: coordinatorSession, ProjectDir: tr.dataDir}, prov)
		testutil.FailErr(t, "record provenance", err)
		return coordinatorSession + "/" + handle
	}
	program := record(evidence.ProgramHTTPProvenance{ProgramID: "program-1", ObservedURLs: []string{"https://example.com/a"}})
	shared := record(evidence.ProgramHTTPProvenance{CustodyPaths: []string{"notes.txt"}, MintedIn: workerSession, MintedWith: workerHandle})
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
	opened, err := db.Open(path)
	testutil.FailErr(t, "open released store", err)
	t.Cleanup(func() { testutil.FailErr(t, "close released store", opened.Close()) })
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
