package app

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type readStateWorker struct {
	id, child string
	actor     workerrecords.Actor
	job       string
	jobs      int
	sent      map[int64]*readStateMessage
}

type readStateMessage struct {
	toCoordinator bool
	readAt        string
	blocked       bool
	round         int64
	needsReply    bool
	answered      bool
}

func (m readStateMessage) state() string {
	switch {
	case m.readAt != "":
		return "read"
	case m.blocked:
		return "blocked"
	}
	return "unread"
}

// readStateWorld is one coordinator with its workers, their store and what the
// generated steps did to each message.
type readStateWorld struct {
	t           *testing.T
	db          *db.Store
	store       *workerrecords.Store
	rng         *rand.Rand
	clock       time.Time
	step        int
	coord, host workerrecords.Actor
	workers     []*readStateWorker

	// states and laterOpenings count what the relations showed.
	states        map[string]int
	laterOpenings int
	// unsettledQueries counts the queries that changed no message.
	unsettledQueries int
}

func newReadStateWorld(t *testing.T) *readStateWorld {
	t.Helper()
	w := &readStateWorld{t: t, db: testdbfixture.Open(t, "read-state.db"), rng: rand.New(rand.NewPCG(43, 13)),
		clock: time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC), states: map[string]int{},
		coord: workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord"},
		host:  workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleHost, PrincipalID: "settlement"}}
	testdbseed.InsertSession(t, w.db, "sess-coord", testdbseed.DefaultProjectID)
	w.store = workerrecords.New(w.db)
	for i := range 3 {
		child := fmt.Sprintf("sess-child-%d", i)
		testdbseed.InsertChildSession(t, w.db, child, "sess-coord")
		made, err := w.store.CreateWorker(t.Context(), w.coord, workerrecords.Op{ID: "create-" + child}, workerrecords.WorkerSpec{
			Name: child, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child,
		})
		testutil.FailErr(t, "create worker", err)
		worker := &readStateWorker{id: made.WorkerID, child: child, sent: map[int64]*readStateMessage{},
			actor: workerrecords.Actor{SessionID: child, Role: workerrecords.RoleWorker, PrincipalID: child}}
		w.workers = append(w.workers, worker)
		w.admit(worker)
	}
	return w
}

func (w *readStateWorld) admit(worker *readStateWorker) {
	w.t.Helper()
	ctx := w.t.Context()
	worker.jobs++
	worker.job = fmt.Sprintf("%s-job-%d", worker.child, worker.jobs)
	_, err := w.db.ExecContext(ctx, `INSERT INTO worker_jobs (
		id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at
	) VALUES (?, ?, 'sess-coord', ?, 'implementer', 'pending', 'p', 'b', ?)`, worker.job, testdbseed.DefaultProjectID, worker.child, timelayout.Format(w.clock))
	testutil.FailErr(w.t, "insert job", err)
	tx, err := w.db.BeginTx(ctx, nil)
	testutil.FailErr(w.t, "begin admit", err)
	defer func() { _ = tx.Rollback() }()
	_, err = w.store.AdmitRoundTx(ctx, tx, w.host, "admit-"+worker.job, worker.id, workerrecords.RoundSpec{
		JobID: worker.job, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local",
	})
	testutil.FailErr(w.t, "admit "+worker.job, err)
	testutil.FailErr(w.t, "commit admit", tx.Commit())
}

// roster is the board's worker list, counted by the store.
func (w *readStateWorld) roster() appWorkerRosterSource {
	return appWorkerRosterSource{rootSession: "sess-coord", records: w.store, namedWorkers: func(ctx context.Context, _ string) ([]api.BoardWorker, error) {
		var out []api.BoardWorker
		for _, worker := range w.workers {
			unread, err := w.store.Messages.UnreadCoordinatorCount(ctx, w.coord, worker.id)
			if err != nil {
				return nil, err
			}
			waiting, err := w.store.Messages.RepliesWaitingCount(ctx, w.coord, worker.id)
			if err != nil {
				return nil, err
			}
			out = append(out, api.BoardWorker{WorkerID: worker.id, Name: worker.child, State: api.WorkerStateWorking, UnreadMessageCount: unread, RepliesWaiting: waiting})
		}
		return out, nil
	}}
}

// openings maps each message to the latest round that opened with it.
func (w *readStateWorld) openings() map[string]int64 {
	w.t.Helper()
	rows, err := w.db.QueryContext(w.t.Context(), `SELECT worker_id, seq, MAX(round) FROM worker_round_openings GROUP BY worker_id, seq`)
	testutil.FailErr(w.t, "read openings", err)
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var seq, round int64
		testutil.FailErr(w.t, "scan opening", rows.Scan(&id, &seq, &round))
		out[fmt.Sprintf("%s/%d", id, seq)] = round
	}
	testutil.FailErr(w.t, "openings", rows.Err())
	return out
}

func (w *readStateWorld) act() {
	w.clock = w.clock.Add(time.Second)
	worker := w.workers[w.rng.IntN(len(w.workers))]
	var seqs []int64
	for seq := int64(1); len(seqs) < len(worker.sent); seq++ {
		if worker.sent[seq] != nil {
			seqs = append(seqs, seq)
		}
	}
	action := w.rng.IntN(6)
	if len(seqs) == 0 {
		action = 0
	}
	switch action {
	case 0, 1:
		w.send(worker, seqs)
	case 2:
		w.read(worker, seqs[w.rng.IntN(len(seqs))])
	case 3:
		w.block(worker, seqs[w.rng.IntN(len(seqs))])
	case 4:
		n, err := db.New(w.db).SettleWorkerRoundByJob(w.t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(timelayout.Format(w.clock)), JobID: worker.job})
		testutil.FailErr(w.t, "settle", err)
		if n != 1 {
			w.t.Fatalf("settle %s touched %d rounds", worker.job, n)
		}
		w.admit(worker)
	case 5:
		w.query(worker, seqs[w.rng.IntN(len(seqs))])
	}
}

// query reads a message in a command's output, whole or screened, as the
// coordinator or as the message's worker. It settles only what the coordinator
// receives; an instruction waits for its worker's round.
func (w *readStateWorld) query(worker *readStateWorker, seq int64) {
	w.t.Helper()
	delivery := &workermessaging.Delivery{Records: w.store}
	m, session, outcome := worker.sent[seq], worker.child, assembly.MessageQueried
	if w.rng.IntN(2) == 0 {
		session = w.coord.SessionID
	}
	if w.rng.IntN(2) == 0 {
		outcome = assembly.MessageScreened
	}
	settles := session == w.coord.SessionID && m.toCoordinator && m.readAt == ""
	unread, err := delivery.Unread(w.t.Context(), session, []api.CommandMessageRead{{WorkerID: worker.id, Round: m.round, Seq: seq}})
	testutil.FailErr(w.t, "unread", err)
	if (len(unread) == 1) != settles {
		w.t.Fatalf("step %d: %s has %d unread messages by query, want settles=%v for %+v", w.step, session, len(unread), settles, *m)
	}
	err = delivery.CommitMessages(w.t.Context(), session, "answer", []assembly.PendingMessageRead{{WorkerID: worker.id, Seq: seq, Recipient: inject.RecipientCoordinator, Outcome: outcome}})
	testutil.FailErr(w.t, "commit query", err)
	switch {
	case !settles:
		w.unsettledQueries++
	case outcome == assembly.MessageScreened:
		m.blocked = true
	default:
		w.storedRead(worker, seq, session)
	}
}

// storedRead takes over the time the store gave a session's read.
func (w *readStateWorld) storedRead(worker *readStateWorker, seq int64, session string) {
	w.t.Helper()
	testutil.FailErr(w.t, "stored read", w.db.QueryRowContext(w.t.Context(), `SELECT read_at FROM worker_message_reads
		WHERE worker_id = ? AND seq = ? AND reader_session_id = ?`, worker.id, seq, session).Scan(&worker.sent[seq].readAt))
}

func (w *readStateWorld) send(worker *readStateWorker, seqs []int64) {
	w.t.Helper()
	toCoordinator := w.rng.IntN(2) == 0
	spec := workerrecords.MessageSpec{Body: fmt.Sprintf("message %d", w.step), NeedsReply: toCoordinator && w.rng.IntN(2) == 0}
	sender := w.coord
	if toCoordinator {
		sender = worker.actor
	} else {
		for _, seq := range seqs {
			if m := worker.sent[seq]; m.toCoordinator && m.needsReply && !m.answered {
				spec.ReplyTo = []int64{seq}
				m.answered = true
				break
			}
		}
	}
	sent, err := w.store.AppendMessage(w.t.Context(), sender, workerrecords.Op{ID: fmt.Sprintf("send-%d", w.step)}, worker.id, spec)
	testutil.FailErr(w.t, "send", err)
	worker.sent[sent.Seq] = &readStateMessage{toCoordinator: toCoordinator, round: int64(worker.jobs), needsReply: spec.NeedsReply}
}

func (w *readStateWorld) recipient(worker *readStateWorker, seq int64) workerrecords.Actor {
	if worker.sent[seq].toCoordinator {
		return w.coord
	}
	return worker.actor
}

func (w *readStateWorld) read(worker *readStateWorker, seq int64) {
	w.t.Helper()
	m, reader := worker.sent[seq], w.recipient(worker, seq)
	_, err := w.store.Messages.RecordOutcomes(w.t.Context(), reader, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: worker.id, Seq: seq}}}, "answer")
	testutil.FailErr(w.t, "read", err)
	if m.readAt == "" {
		w.storedRead(worker, seq, reader.SessionID)
	}
}

func (w *readStateWorld) block(worker *readStateWorker, seq int64) {
	w.t.Helper()
	_, err := w.store.Messages.RecordOutcomes(w.t.Context(), w.recipient(worker, seq), workerrecords.MessageOutcomes{Screened: []workerrecords.MessageRef{{WorkerID: worker.id, Seq: seq}}}, "")
	testutil.FailErr(w.t, "block", err)
	worker.sent[seq].blocked = true
}

// check compares the relations with the messages for the coordinator and for
// each worker, which sees only itself.
func (w *readStateWorld) check() {
	w.t.Helper()
	openings := w.openings()
	deps := coordinationrecords.Deps{SessionID: "sess-coord", RootSessionID: "sess-coord", Workers: w.roster()}
	w.checkReader("coordinator", deps, w.workers, openings)
	for _, worker := range w.workers {
		deps.SessionID, deps.IsWorker, deps.WorkerID = worker.child, true, worker.id
		w.checkReader(worker.child, deps, []*readStateWorker{worker}, openings)
	}
}

func (w *readStateWorld) checkReader(reader string, deps coordinationrecords.Deps, visible []*readStateWorker, openings map[string]int64) {
	w.t.Helper()
	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, deps)
	got, _, err := readers.WorkerRounds(w.t.Context(), recordrelations.Request{})
	testutil.FailErr(w.t, "read worker_rounds", err)
	rows := map[string]recordrelations.WorkerRoundsRow{}
	for _, row := range got {
		rows[fmt.Sprintf("%s/%d", row.WorkerId, row.Seq)] = row
	}
	total := 0
	unread, waiting := map[string]int64{}, map[string]int64{}
	for _, worker := range visible {
		for seq, m := range worker.sent {
			total++
			key := fmt.Sprintf("%s/%d", worker.id, seq)
			row, ok := rows[key]
			if !ok {
				w.t.Fatalf("step %d %s: no row for %s", w.step, reader, key)
			}
			outstanding := m.state() == "unread" && m.toCoordinator != deps.IsWorker
			if outstanding {
				unread[worker.id]++
			}
			if m.toCoordinator && m.needsReply && !m.answered {
				waiting[worker.id]++
			}
			opened := openings[key]
			if opened == m.round {
				opened = 0
			}
			w.checkRow(reader+" "+key, row, *m, opened, outstanding)
		}
	}
	if len(got) != total {
		w.t.Fatalf("step %d %s: %d rows, want %d", w.step, reader, len(got), total)
	}
	listed, _, err := readers.Workers(w.t.Context(), recordrelations.Request{})
	testutil.FailErr(w.t, "read workers", err)
	if len(listed) != len(visible) {
		w.t.Fatalf("step %d %s: %d workers, want %d", w.step, reader, len(listed), len(visible))
	}
	for _, row := range listed {
		if row.UnreadMessages != unread[row.WorkerId] || row.RepliesWaiting != waiting[row.WorkerId] || row.ResultsAhead != workerrecords.DefaultResultsAhead {
			w.t.Fatalf("step %d %s %s: unread=%d waiting=%d results_ahead=%d, want %d %d %d", w.step, reader, row.WorkerId,
				row.UnreadMessages, row.RepliesWaiting, row.ResultsAhead, unread[row.WorkerId], waiting[row.WorkerId], workerrecords.DefaultResultsAhead)
		}
	}
}

func (w *readStateWorld) checkRow(name string, row recordrelations.WorkerRoundsRow, m readStateMessage, opened int64, outstanding bool) {
	w.t.Helper()
	gotRead, gotOpened, wantUnread := "", int64(0), int64(0)
	if row.ReadAt != nil {
		gotRead = *row.ReadAt
	}
	if row.OpenedRound != nil {
		gotOpened = *row.OpenedRound
	}
	if outstanding {
		wantUnread = 1
	}
	if row.ReadState != m.state() || gotRead != m.readAt || gotOpened != opened || row.Unread != wantUnread {
		w.t.Fatalf("step %d %s: state=%s read_at=%q opened=%d unread=%d, want %s %q %d %d",
			w.step, name, row.ReadState, gotRead, gotOpened, row.Unread, m.state(), m.readAt, opened, wantUnread)
	}
	w.states[row.ReadState]++
	if gotOpened != 0 {
		w.laterOpenings++
	}
}

// For every reader of a generated topology the read columns of worker_rounds
// and the message counts of workers equal what was sent, read, blocked,
// opened and answered, and unread rows are exactly the outstanding messages.
// A query settles only messages that its reader receives as a coordinator.
func TestReadStateRelationsAgreeWithTheStoreForEveryReader(t *testing.T) {
	w := newReadStateWorld(t)
	for w.step = 1; w.step <= 160; w.step++ {
		w.act()
		w.check()
	}
	if w.states["unread"] == 0 || w.states["read"] == 0 || w.states["blocked"] == 0 || w.laterOpenings == 0 || w.unsettledQueries == 0 {
		t.Fatalf("generated sequence never reached every state: %v, opened in a later round %d times, %d queries without effect", w.states, w.laterOpenings, w.unsettledQueries)
	}
}
