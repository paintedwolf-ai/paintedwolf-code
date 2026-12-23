package app

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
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

// For every reader of a generated topology the read columns of worker_rounds
// and the message counts of workers equal what was sent, read, blocked,
// opened and answered, and unread rows are exactly the outstanding messages.
func TestReadStateRelationsAgreeWithTheStoreForEveryReader(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "read-state.db")
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	store := workerrecords.New(sqlDB)
	clock := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	coord := workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord"}
	host := workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleHost, PrincipalID: "settlement"}
	step := 0
	nextOp := func(kind string) workerrecords.Op { return workerrecords.Op{ID: fmt.Sprintf("%s-%d", kind, step)} }
	admit := func(w *readStateWorker) {
		w.jobs++
		w.job = fmt.Sprintf("%s-job-%d", w.child, w.jobs)
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at
		) VALUES (?, ?, 'sess-coord', ?, 'implementer', 'pending', 'p', 'b', ?)`, w.job, testdbseed.DefaultProjectID, w.child, timelayout.Format(clock))
		testutil.FailErr(t, "insert job", err)
		tx, err := sqlDB.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin admit", err)
		_, err = store.AdmitRoundTx(ctx, tx, host, "admit-"+w.job, w.id, workerrecords.RoundSpec{
			JobID: w.job, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit "+w.job, err)
		testutil.FailErr(t, "commit admit", tx.Commit())
	}
	var workers []*readStateWorker
	for i := range 3 {
		child := fmt.Sprintf("sess-child-%d", i)
		testdbseed.InsertChildSession(t, sqlDB, child, "sess-coord")
		made, err := store.CreateWorker(ctx, coord, workerrecords.Op{ID: "create-" + child}, workerrecords.WorkerSpec{
			Name: child, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child,
		})
		testutil.FailErr(t, "create worker", err)
		w := &readStateWorker{id: made.WorkerID, child: child, sent: map[int64]*readStateMessage{},
			actor: workerrecords.Actor{SessionID: child, Role: workerrecords.RoleWorker, PrincipalID: child}}
		workers = append(workers, w)
		admit(w)
	}

	source := appWorkerRosterSource{rootSession: "sess-coord", records: store, namedWorkers: func(ctx context.Context, _ string) ([]api.BoardWorker, error) {
		var out []api.BoardWorker
		for _, w := range workers {
			unread, err := store.Messages.UnreadCoordinatorCount(ctx, coord, w.id)
			if err != nil {
				return nil, err
			}
			waiting, err := store.Messages.RepliesWaitingCount(ctx, coord, w.id)
			if err != nil {
				return nil, err
			}
			out = append(out, api.BoardWorker{WorkerID: w.id, Name: w.child, State: api.WorkerStateWorking, UnreadMessageCount: unread, RepliesWaiting: waiting})
		}
		return out, nil
	}}

	states, differentRound := map[string]int{}, 0
	check := func() {
		t.Helper()
		openings := map[string]int64{}
		rows, err := sqlDB.QueryContext(ctx, `SELECT worker_id, seq, MAX(round) FROM worker_round_openings GROUP BY worker_id, seq`)
		testutil.FailErr(t, "read openings", err)
		for rows.Next() {
			var id string
			var seq, round int64
			testutil.FailErr(t, "scan opening", rows.Scan(&id, &seq, &round))
			openings[fmt.Sprintf("%s/%d", id, seq)] = round
		}
		testutil.FailErr(t, "openings", rows.Err())
		testutil.FailErr(t, "close openings", rows.Close())
		for reader := -1; reader < len(workers); reader++ {
			deps := coordinationrecords.Deps{SessionID: "sess-coord", RootSessionID: "sess-coord", Workers: source}
			visible := workers
			if reader >= 0 {
				visible = workers[reader : reader+1]
				deps.SessionID, deps.IsWorker, deps.WorkerID = visible[0].child, true, visible[0].id
			}
			readers := &recordrelations.Readers{}
			coordinationrecords.Bind(readers, deps)
			got, _, err := readers.WorkerRounds(ctx, recordrelations.Request{})
			testutil.FailErr(t, "read worker_rounds", err)
			total, wantUnread := 0, map[string]int64{}
			wantWaiting := map[string]int64{}
			for _, w := range visible {
				total += len(w.sent)
				for _, m := range w.sent {
					if m.state() == "unread" && m.toCoordinator == (reader < 0) {
						wantUnread[w.id]++
					}
					if m.toCoordinator && m.needsReply && !m.answered {
						wantWaiting[w.id]++
					}
				}
			}
			if len(got) != total {
				t.Fatalf("step %d reader %d: %d rows, want %d", step, reader, len(got), total)
			}
			for _, row := range got {
				var m *readStateMessage
				for _, w := range visible {
					if w.id == row.WorkerId {
						m = w.sent[row.Seq]
					}
				}
				if m == nil {
					t.Fatalf("step %d reader %d: unexpected row %+v", step, reader, row)
				}
				opened := openings[fmt.Sprintf("%s/%d", row.WorkerId, row.Seq)]
				if opened == m.round {
					opened = 0
				}
				unread := int64(0)
				if m.state() == "unread" && m.toCoordinator == (reader < 0) {
					unread = 1
				}
				gotRead, gotOpened := "", int64(0)
				if row.ReadAt != nil {
					gotRead = *row.ReadAt
				}
				if row.OpenedRound != nil {
					gotOpened = *row.OpenedRound
				}
				if row.ReadState != m.state() || gotRead != m.readAt || gotOpened != opened || row.Unread != unread {
					t.Fatalf("step %d reader %d %s/%d: state=%s read_at=%q opened=%d unread=%d, want %s %q %d %d",
						step, reader, row.WorkerId, row.Seq, row.ReadState, gotRead, gotOpened, row.Unread, m.state(), m.readAt, opened, unread)
				}
				states[row.ReadState]++
				if gotOpened != 0 {
					differentRound++
				}
			}
			listed, _, err := readers.Workers(ctx, recordrelations.Request{})
			testutil.FailErr(t, "read workers", err)
			if len(listed) != len(visible) {
				t.Fatalf("step %d reader %d: %d workers, want %d", step, reader, len(listed), len(visible))
			}
			for _, row := range listed {
				if row.UnreadMessages != wantUnread[row.WorkerId] || row.RepliesWaiting != wantWaiting[row.WorkerId] || row.ResultsAhead != workerrecords.DefaultResultsAhead {
					t.Fatalf("step %d reader %d %s: unread=%d waiting=%d results_ahead=%d, want %d %d %d", step, reader, row.WorkerId,
						row.UnreadMessages, row.RepliesWaiting, row.ResultsAhead, wantUnread[row.WorkerId], wantWaiting[row.WorkerId], workerrecords.DefaultResultsAhead)
				}
			}
		}
	}

	rng := rand.New(rand.NewPCG(43, 13))
	for step = 1; step <= 160; step++ {
		clock = clock.Add(time.Second)
		w := workers[rng.IntN(len(workers))]
		var seqs []int64
		for seq := int64(1); len(seqs) < len(w.sent); seq++ {
			if w.sent[seq] != nil {
				seqs = append(seqs, seq)
			}
		}
		action := rng.IntN(6)
		if len(seqs) == 0 {
			action = 0
		}
		switch action {
		case 0, 1:
			toCoordinator := rng.IntN(2) == 0
			spec := workerrecords.MessageSpec{Body: fmt.Sprintf("message %d", step), NeedsReply: toCoordinator && rng.IntN(2) == 0}
			sender := coord
			if toCoordinator {
				sender = w.actor
			} else {
				for _, seq := range seqs {
					if m := w.sent[seq]; m.toCoordinator && m.needsReply && !m.answered {
						spec.ReplyTo = []int64{seq}
						m.answered = true
						break
					}
				}
			}
			sent, err := store.AppendMessage(ctx, sender, nextOp("send"), w.id, spec)
			testutil.FailErr(t, "send", err)
			w.sent[sent.Seq] = &readStateMessage{toCoordinator: toCoordinator, round: int64(w.jobs), needsReply: spec.NeedsReply}
		case 2, 3:
			seq := seqs[rng.IntN(len(seqs))]
			m, reader := w.sent[seq], w.actor
			if m.toCoordinator {
				reader = coord
			}
			if action == 3 {
				_, err := store.Messages.RecordOutcomes(ctx, reader, workerrecords.MessageOutcomes{Screened: []workerrecords.MessageRef{{WorkerID: w.id, Seq: seq}}}, "")
				testutil.FailErr(t, "block", err)
				m.blocked = true
				break
			}
			_, err := store.Messages.RecordOutcomes(ctx, reader, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: w.id, Seq: seq}}}, "answer")
			testutil.FailErr(t, "read", err)
			if m.readAt == "" {
				testutil.FailErr(t, "stored read", sqlDB.QueryRowContext(ctx, `SELECT read_at FROM worker_message_reads
					WHERE worker_id = ? AND seq = ? AND reader_session_id = ?`, w.id, seq, reader.SessionID).Scan(&m.readAt))
			}
		case 4:
			n, err := db.New(sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(timelayout.Format(clock)), JobID: w.job})
			testutil.FailErr(t, "settle", err)
			if n != 1 {
				t.Fatalf("settle %s touched %d rounds", w.job, n)
			}
			admit(w)
		}
		check()
	}
	if states["unread"] == 0 || states["read"] == 0 || states["blocked"] == 0 || differentRound == 0 {
		t.Fatalf("generated sequence never reached every state: %v, opened in a later round %d times", states, differentRound)
	}
}
