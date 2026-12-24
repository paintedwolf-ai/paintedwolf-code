package workermessaging_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// noRoots answers for commits that change no root.
type noRoots struct{}

func (noRoots) HoldRoot(context.Context, string, string) (recordcommits.HeldRoot, error) {
	return nil, errors.New("a note changes no root")
}

func noteOperation(t *testing.T) recordrelations.WriteOperation {
	t.Helper()
	rel, ok := recordrelations.Lookup(string(recordrelations.Notes))
	if !ok || rel.Write == nil {
		t.Fatal("notes is not writable")
	}
	return rel.Write.Operations[0]
}

// insert commits rows into notes as one statement of the coordinator's command.
func (f *deliveryFixture) insert(t *testing.T, call string, rows ...map[string]any) (recordcommits.Record, error) {
	t.Helper()
	return f.insertAs(t, "coord", call, rows...)
}

func (f *deliveryFixture) insertAs(t *testing.T, session, call string, rows ...map[string]any) (recordcommits.Record, error) {
	t.Helper()
	op := noteOperation(t)
	store := recordcommits.New(f.db, db.New(f.db), recordcommits.Options{Roots: noRoots{}, Services: map[string]recordcommits.Service{op.Service: workermessaging.NoteRows{Records: f.records, NeedsReply: func(_ context.Context, coordinator, job string) {
		f.woken = append(f.woken, coordinator+" "+job)
	}}}})
	requests := make([]recordrelations.WriteRequest, len(rows))
	for i, values := range rows {
		requests[i] = recordrelations.WriteRequest{
			Relation: recordrelations.Notes, Service: op.Service, Op: recordrelations.RequestInsert,
			Values: values, ID: fmt.Sprintf("%s-%d", call, i), Settles: op.Settles, Effect: op.Effect,
		}
	}
	c := store.Begin(session, call, session)
	p, err := c.Propose(t.Context(), "op-"+call, requests, nil)
	if err != nil {
		return recordcommits.Record{}, err
	}
	return c.Commit(t.Context(), p)
}

// workerStates puts the fixture's worker into every state that takes a note.
var workerStates = map[string]func(*testing.T, *deliveryFixture){
	"working": func(*testing.T, *deliveryFixture) {},
	"parked": func(t *testing.T, f *deliveryFixture) {
		t.Helper()
		_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'waiting' WHERE id = 'job-1'`)
		testutil.FailErr(t, "park", err)
	},
	"stopped": func(t *testing.T, f *deliveryFixture) {
		t.Helper()
		_, err := f.records.RequestStop(t.Context(), f.coord, f.workerID, "enough")
		testutil.FailErr(t, "stop", err)
	},
	"finished": func(t *testing.T, f *deliveryFixture) {
		t.Helper()
		f.settle(t, "job-1")
	},
}

func (f *deliveryFixture) settle(t *testing.T, job string) {
	t.Helper()
	_, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString("2026-12-23T10:00:00Z"), JobID: job})
	testutil.FailErr(t, "settle "+job, err)
}

// messageReaders answers what each query over worker_messages says of the
// fixture's worker. A query that is nil here lists messages, notes included, and
// decides nothing.
func (f *deliveryFixture) messageReaders(ctx context.Context) map[string]func(*db.Queries) (any, error) {
	return map[string]func(*db.Queries) (any, error){
		"GetWorkerMessageBySeq":           nil,
		"ListWorkerMessagesBefore":        nil,
		"GetWorkerMessageHistoryRevision": nil,
		"CountUnreadWorkerNotes":          nil,
		"ListOutstandingWorkerMessages": func(q *db.Queries) (any, error) {
			return q.ListOutstandingWorkerMessages(ctx, db.ListOutstandingWorkerMessagesParams{
				WorkerID: f.workerID, RecipientRole: "worker", InstructionsOnly: 1, ReaderSessionID: "child", PageLimit: 100,
			})
		},
		"ListWorkerRoundOpeningMessages": func(q *db.Queries) (any, error) {
			return q.ListWorkerRoundOpeningMessages(ctx, db.ListWorkerRoundOpeningMessagesParams{WorkerID: f.workerID, Round: 1})
		},
		"ListWorkerInstructionsToPlace": func(q *db.Queries) (any, error) {
			return q.ListWorkerInstructionsToPlace(ctx, db.ListWorkerInstructionsToPlaceParams{WorkerID: f.workerID, RoundOrdinal: 1, ReaderSessionID: "child"})
		},
		"GetWorkerRoundProvenanceByJob": func(q *db.Queries) (any, error) {
			return q.GetWorkerRoundProvenanceByJob(ctx, "job-1")
		},
		"CountCoordinatorUnreadMessages": func(q *db.Queries) (any, error) {
			return q.CountCoordinatorUnreadMessages(ctx, db.CountCoordinatorUnreadMessagesParams{SessionID: "coord", ReaderSessionID: "coord"})
		},
		"CountUnreadCoordinatorWorkerMessages": func(q *db.Queries) (any, error) {
			return q.CountUnreadCoordinatorWorkerMessages(ctx, db.CountUnreadCoordinatorWorkerMessagesParams{WorkerID: f.workerID, ReaderSessionID: "coord"})
		},
		"ListWorkersAwaitingReply": func(q *db.Queries) (any, error) {
			return q.ListWorkersAwaitingReply(ctx, "coord")
		},
		"CountWaitingCoordinatorReplyRequests": func(q *db.Queries) (any, error) {
			return q.CountWaitingCoordinatorReplyRequests(ctx, f.workerID)
		},
	}
}

var (
	readsMessages = regexp.MustCompile(`(?i)\b(FROM|JOIN)\s+worker_messages\b`)
	queryName     = regexp.MustCompile(`(?m)^-- name: (\w+)`)
)

// declaredMessageReaders finds every query over worker_messages in the module:
// the named ones by name, any other by its file.
func declaredMessageReaders(t *testing.T) []string {
	t.Helper()
	var out []string
	module := os.DirFS("../..")
	testutil.FailErr(t, "walk module", fs.WalkDir(module, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		generated := strings.HasSuffix(path, ".sql.go") || strings.HasSuffix(path, "_test.go")
		schema := path == "internal/db/schema.sql" || strings.HasPrefix(path, "internal/db/migrations/")
		if generated || schema || !strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, ".sql") {
			return nil
		}
		body, err := fs.ReadFile(module, path)
		if err != nil || !readsMessages.Match(body) {
			return err
		}
		names := queryName.FindAllSubmatchIndex(body, -1)
		if len(names) == 0 {
			out = append(out, path)
		}
		for i, at := range names {
			end := len(body)
			if i+1 < len(names) {
				end = names[i+1][0]
			}
			if readsMessages.Match(body[at[0]:end]) {
				out = append(out, string(body[at[2]:at[3]]))
			}
		}
		return nil
	}))
	slices.Sort(out)
	return out
}

// tables returns every table's rows.
func (f *deliveryFixture) tables(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, name := range f.column(t, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND sql NOT LIKE 'CREATE VIRTUAL%'`) {
		rows, err := f.db.QueryContext(t.Context(), `SELECT * FROM "`+name+`"`)
		testutil.FailErr(t, "read "+name, err)
		columns, err := rows.Columns()
		testutil.FailErr(t, "columns of "+name, err)
		for rows.Next() {
			cells, targets := make([]any, len(columns)), make([]any, len(columns))
			for i := range cells {
				targets[i] = &cells[i]
			}
			testutil.FailErr(t, "scan "+name, rows.Scan(targets...))
			row := make([]string, len(columns))
			for i, column := range columns {
				// The sequence counter and the change time move with every message.
				if name == "workers" && (column == "next_message_seq" || column == "updated_at") {
					continue
				}
				row[i] = fmt.Sprintf("%s=%v", column, cells[i])
			}
			out[name] = append(out[name], strings.Join(row, " "))
		}
		testutil.FailErr(t, "rows of "+name, errors.Join(rows.Err(), rows.Close()))
		slices.Sort(out[name])
	}
	return out
}

func (f *deliveryFixture) column(t *testing.T, query string) []string {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), query)
	testutil.FailErr(t, query, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var value string
		testutil.FailErr(t, "scan", rows.Scan(&value))
		out = append(out, value)
	}
	testutil.FailErr(t, query, rows.Err())
	return out
}

// noteTables are the only tables a note without a reply changes: the message,
// the record of the commit that sent it, and the ledger of what happened.
var noteTables = []string{
	"event_log", "event_log_audience", "event_log_seen", "event_log_session_views", "event_log_visibility_epochs",
	"record_commits", "worker_messages", "worker_operations",
}

// In every state of a worker a note changes nothing but what the worker can
// read. No reader of worker_messages takes it for direction, so it opens no
// round, wakes nobody and is never placed in the conversation.
func TestANoteChangesOnlyWhatItsWorkerCanRead(t *testing.T) {
	for name, enter := range workerStates {
		t.Run(name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			f.send(t, f.child, "question", "which parser?", true)
			instruction := f.send(t, f.coord, "instruction", "use the fast one", false)
			enter(t, f)

			readers := f.messageReaders(t.Context())
			var known []string
			for reader := range readers {
				known = append(known, reader)
			}
			slices.Sort(known)
			if found := declaredMessageReaders(t); !slices.Equal(found, known) {
				t.Fatalf("readers of worker_messages are %v; say for each of %v whether a note changes its answer", found, known)
			}
			answers := func() map[string]any {
				out := map[string]any{}
				for reader, read := range readers {
					if read == nil {
						continue
					}
					got, err := read(db.New(f.db))
					testutil.FailErr(t, reader, err)
					out[reader] = got
				}
				return out
			}
			direction, tables := answers(), f.tables(t)

			record, err := f.insert(t, "note", map[string]any{"worker_id": f.workerID, "text": "the slow one is being removed"})
			testutil.FailErr(t, "insert note", err)

			for reader, after := range answers() {
				if !reflect.DeepEqual(direction[reader], after) {
					t.Errorf("%s = %+v after the note, want %+v", reader, after, direction[reader])
				}
			}
			for table, after := range f.tables(t) {
				if !slices.Equal(tables[table], after) && !slices.Contains(noteTables, table) {
					t.Errorf("the note changed %s:\n%s\nwant\n%s", table, strings.Join(after, "\n"), strings.Join(tables[table], "\n"))
				}
			}
			for _, placed := range f.take(t) {
				if placed != instruction {
					t.Errorf("placed %s, want only the instruction", placed)
				}
			}
			unread, err := f.delivery.UnreadNotes(t.Context(), childSession)
			testutil.FailErr(t, "unread notes", err)
			if unread != 1 || len(record.CommitOutcome.Rows) != 1 || record.CommitOutcome.Rows[0].RowID != "note-0" {
				t.Fatalf("%d unread notes, outcome %+v", unread, record.CommitOutcome)
			}
		})
	}
}

// The round after a note opens with the instructions alone.
func TestANoteIsInNoOpeningSet(t *testing.T) {
	f := newDeliveryFixture(t)
	f.settle(t, "job-1")
	_, err := f.insert(t, "before", map[string]any{"worker_id": f.workerID, "text": "for later"})
	testutil.FailErr(t, "insert note", err)
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-2', ?, 'coord', 'child', 'implementer', 'running', 'p', 'b', '2026-12-23T10:00:00Z')`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "insert job", err)
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-2"}, f.workerID, workerrecords.RoundSpec{JobID: "job-2", Instruction: "go on", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)

	frame, ok, err := f.records.RoundFrame(t.Context(), f.child)
	testutil.FailErr(t, "round frame", err)
	if !ok || len(frame.Instructions) != 1 || frame.Instructions[0].Body != "go on" {
		t.Fatalf("round 2 opened with %+v", frame.Instructions)
	}
}

// A worker's query reads its notes, once each. Its instructions stay unread,
// because they reach it in its rounds.
func TestAWorkersQueryReadsNotesAndNeverInstructions(t *testing.T) {
	f := newDeliveryFixture(t)
	f.send(t, f.coord, "instruction", "use the fast one", false)
	_, err := f.insert(t, "two", map[string]any{"worker_id": f.workerID, "text": "first"}, map[string]any{"worker_id": f.workerID, "text": "second"})
	testutil.FailErr(t, "insert notes", err)

	all := []api.CommandMessageRead{{WorkerID: f.workerID, Round: 1, Seq: 1}, {WorkerID: f.workerID, Round: 1, Seq: 2}, {WorkerID: f.workerID, Round: 1, Seq: 3}}
	unread, err := f.delivery.Unread(t.Context(), "child", all)
	testutil.FailErr(t, "unread", err)
	if !slices.Equal(unread, all[1:]) {
		t.Fatalf("unread by query = %+v, want %+v", unread, all[1:])
	}
	var queried []assembly.PendingMessageRead
	for _, message := range all {
		queried = append(queried, assembly.PendingMessageRead{WorkerID: message.WorkerID, Seq: message.Seq, Outcome: assembly.MessageQueried})
	}
	for _, response := range []string{"first answer", "second answer"} {
		testutil.FailErr(t, response, f.delivery.CommitMessages(t.Context(), "child", response, assembly.MessageReads{Pending: queried}))
	}
	if got := f.column(t, `SELECT seq || ' ' || source || ' ' || ref FROM worker_message_reads ORDER BY seq`); !slices.Equal(got, []string{"2 query first answer", "3 query first answer"}) {
		t.Fatalf("reads = %v", got)
	}
}

// One statement answers several questions, and a refused row sends nothing.
func TestNotesAnswerQuestionsAllOrNone(t *testing.T) {
	f := newDeliveryFixture(t)
	f.send(t, f.child, "q1", "which parser?", true)
	f.send(t, f.child, "q2", "which tests?", true)
	row := func(text string, replyTo any) map[string]any {
		return map[string]any{"worker_id": f.workerID, "text": text, "reply_to": replyTo}
	}
	messages := func() []string {
		return f.column(t, `SELECT seq || ' ' || kind || ' ' || body FROM worker_messages ORDER BY seq`)
	}
	states := func() []string {
		return f.column(t, `SELECT seq || ' ' || state FROM worker_reply_requests ORDER BY seq`)
	}
	before := messages()

	for name, bad := range map[string]struct {
		row    map[string]any
		code   policycode.Code
		reason string
	}{
		"too long":              {row(strings.Repeat("x", workerrecords.MaxMessageBodyBytes), nil), policycode.WorkerMessageTooLarge, ""},
		"answers nothing":       {row("yes", "[9]"), policycode.MessageCoordinatorReplyUnknown, ""},
		"answers a non-message": {row("yes", "[0]"), policycode.MessageCoordinatorReplyUnknown, ""},
		"answers no list":       {row("yes", int64(1)), "", "reply_to_is_a_list_of_message_numbers"},
		"empty":                 {row("  ", nil), "", "text_required"},
		"unknown worker":        {map[string]any{"worker_id": "nobody", "text": "hello"}, "", "worker_not_found"},
	} {
		_, err := f.insert(t, name, row("sent with it", "[1]"), bad.row)
		var refused *recordrelations.RequestRefusedError
		var invalid *recordrelations.RequestInvalidError
		switch {
		case errors.As(err, &refused):
			if refused.Code != bad.code || refused.Position != 2 {
				t.Errorf("%s: refused %+v", name, refused)
			}
		case errors.As(err, &invalid):
			if bad.code != "" || invalid.Reason != bad.reason {
				t.Errorf("%s: invalid %+v", name, invalid)
			}
		default:
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := messages(); !slices.Equal(got, before) {
		t.Fatalf("refused commits sent %v", got)
	}

	_, err := f.insert(t, "both", row("the fast one, and all of them", "[1,2]"))
	testutil.FailErr(t, "answer both", err)
	if got := states(); !slices.Equal(got, []string{"1 answered", "2 answered"}) {
		t.Fatalf("reply requests = %v", got)
	}
}

// Every open worker takes a note and a closed one takes none.
func TestAClosedWorkerTakesNoNote(t *testing.T) {
	f := newDeliveryFixture(t)
	f.settle(t, "job-1")
	_, err := f.db.ExecContext(t.Context(), `UPDATE workers SET closed_at = '2026-12-23T10:00:00Z' WHERE id = ?`, f.workerID)
	testutil.FailErr(t, "close", err)
	_, err = f.insert(t, "late", map[string]any{"worker_id": f.workerID, "text": "too late"})
	var invalid *recordrelations.RequestInvalidError
	if !errors.As(err, &invalid) || invalid.Reason != "worker_closed" || invalid.RowID != f.workerID {
		t.Fatalf("note to a closed worker: %v", err)
	}
}

// A worker's row is the message that its coordinator gets: stored with the same
// number, text, links and events as a message sent through the records service,
// refused for the same reasons, and waking the coordinator only for a question.
func TestAWorkersRowIsItsMessageToTheCoordinator(t *testing.T) {
	sent, refusedRows := 0, 0
	for _, text := range []string{"done with the parser", "two\nlines, \"quoted\"", strings.Repeat("x", workerrecords.MaxMessageBodyBytes)} {
		for needsReply := range int64(2) {
			for list, replyTo := range map[string][]int64{"": nil, "[]": {}, "[1]": {1}, "[2,1,2]": {2, 1, 2}, "[3]": {3}, "[7]": {7}, "[-1]": {-1}} {
				bySend, byRow := newDeliveryFixture(t), newDeliveryFixture(t)
				for _, f := range []*deliveryFixture{bySend, byRow} {
					f.send(t, f.coord, "first", "use the fast one", false)
					f.send(t, f.coord, "second", "and add tests", false)
					f.send(t, f.child, "third", "on it", false)
				}
				_, sendErr := bySend.records.AppendMessage(t.Context(), bySend.child, workerrecords.Op{ID: "sent"}, bySend.workerID,
					workerrecords.MessageSpec{Body: text, NeedsReply: needsReply == 1, ReplyTo: replyTo})
				row := map[string]any{"text": text, "needs_reply": needsReply}
				if list != "" {
					row["reply_to"] = list
				}
				_, rowErr := byRow.insertAs(t, "child", "row", row)

				var refused *recordrelations.RequestRefusedError
				var tooLarge *workerrecords.MessageTooLargeError
				switch {
				case sendErr == nil && rowErr == nil:
					sent++
				case errors.As(rowErr, &refused):
					refusedRows++
					var want policycode.Code
					switch {
					case errors.As(sendErr, &tooLarge):
						want = policycode.WorkerMessageTooLarge
					case errors.Is(sendErr, workerrecords.ErrReplyUnknown):
						want = policycode.MessageCoordinatorReplyUnknown
					}
					if refused.Code != want {
						t.Errorf("reply_to %q: row refused with %s, message with %v", list, refused.Code, sendErr)
					}
				default:
					t.Errorf("reply_to %q: row %v, message %v", list, rowErr, sendErr)
				}
				for what, query := range map[string]string{
					"messages": `SELECT seq || ' ' || sender_role || ' ' || recipient_role || ' ' || kind || ' ' || COALESCE(round_ordinal, 0) || ' ' || needs_reply || ' ' || body FROM worker_messages ORDER BY seq`,
					"links":    `SELECT message_seq || ' answers ' || reply_to_seq FROM worker_message_replies ORDER BY message_seq, reply_to_seq`,
					"requests": `SELECT seq || ' ' || state FROM worker_reply_requests ORDER BY seq`,
					"events":   `SELECT kind || ' ' || COALESCE(task_id, '') FROM event_log ORDER BY global_seq`,
				} {
					if got, want := byRow.column(t, query), bySend.column(t, query); !slices.Equal(got, want) {
						t.Errorf("reply_to %q needs_reply %d: %s = %v, want %v", list, needsReply, what, got, want)
					}
				}
				var want []string
				if rowErr == nil && needsReply == 1 {
					want = []string{"coord job-1"}
				}
				if !slices.Equal(byRow.woken, want) {
					t.Errorf("woken %v, want %v", byRow.woken, want)
				}
			}
		}
	}
	if sent < 8 || refusedRows < 8 {
		t.Fatalf("%d sent and %d refused", sent, refusedRows)
	}
}
