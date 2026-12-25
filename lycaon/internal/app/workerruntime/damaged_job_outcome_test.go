package workerruntime

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// parentTranscript records what the delivery of an outcome writes for the coordinator.
type parentTranscript struct {
	*worker.SessionOutcomeBridge
	card *api.WorkerSummaryMeta
}

func newParentTranscript(queue *worker.SQLQueue) *parentTranscript {
	p := &parentTranscript{}
	digests := workeroutcomes.NewDigests()
	summaries := workeroutcomes.NewSummaries(workeroutcomes.SummaryPorts{
		SessionStore:    p,
		TranscriptStore: p,
		EvidenceStore:   p,
		Tasks:           queue,
		Limits:          p,
		Verification:    p,
		Resources:       p,
		Delivery:        p,
		Cards:           p,
		Digests:         digests,
		OverlayStatus: func(_ context.Context, s api.WorkerSummaryStatus, _ *api.WorkerTask) api.WorkerSummaryStatus {
			return s
		},
		OverlayPending: func(context.Context, *api.WorkerTask) bool { return false },
	})
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
		Tasks: queue, Digests: digests, Summaries: summaries, Proofs: p, WorkflowSource: p,
		Cancellations: workeroutcomes.NewCancellations(workeroutcomes.CancellationPorts{Cards: p}),
	})
	p.SessionOutcomeBridge = &worker.SessionOutcomeBridge{Results: results}
	return p
}

func (p *parentTranscript) Project(_ context.Context, _, _ string, card *api.WorkerSummaryMeta) error {
	p.card = card
	return nil
}

func (p *parentTranscript) ProjectOccurrence(ctx context.Context, parentID, jobID, _ string, card *api.WorkerSummaryMeta) error {
	return p.Project(ctx, parentID, jobID, card)
}

func (*parentTranscript) Get(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id}, nil
}

func (*parentTranscript) SetSessionStatus(context.Context, string, api.SessionStatus) error {
	return nil
}

func (*parentTranscript) GetMessages(context.Context, string) ([]api.Message, error) {
	return nil, nil
}

func (*parentTranscript) GetWorkerJobMessages(context.Context, string, string) ([]api.Message, error) {
	return nil, nil
}

func (*parentTranscript) UserIntentBefore(context.Context, string, time.Time) (time.Time, error) {
	return time.Time{}, nil
}

func (*parentTranscript) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return evidence.Ledger{}, nil
}

func (*parentTranscript) SeedSecretExposure(context.Context, string) error   { return nil }
func (*parentTranscript) SeedUntrustedContent(context.Context, string) error { return nil }
func (*parentTranscript) SessionSecretExposure(context.Context, string) (bool, error) {
	return false, nil
}
func (*parentTranscript) UpsertEvidenceRecord(context.Context, string, evidence.Record) error {
	return nil
}
func (*parentTranscript) WorkerSummaryMaxChars(context.Context, *api.Session) int  { return 4096 }
func (*parentTranscript) Revision(context.Context, string) (string, string)        { return "", "" }
func (*parentTranscript) SourceVerifyCommand(context.Context, string) string       { return "" }
func (*parentTranscript) DisposeRuntime(context.Context, string) error             { return nil }
func (*parentTranscript) WorkerSourceRuns(context.Context, string) ([]workercompletion.WorkerInvocationReceipt, error) {
	return nil, nil
}
func (*parentTranscript) Evaluate(_ context.Context, env workercompletion.WorkerCompletionEnvelope) (workeroutcomes.DeliveryResult, error) {
	return workeroutcomes.DeliveryResult{Envelope: env}, nil
}

func (*parentTranscript) RecordWorkerTerminalProof(context.Context, string, string, string) error {
	return nil
}

func (*parentTranscript) ScaffoldVarsForSession(context.Context, string) (map[string]any, error) {
	return nil, nil
}

// onePassQueue ends the poller when its first maintenance pass is over and it asks for work.
type onePassQueue struct {
	*worker.SQLQueue
	passed context.CancelFunc
}

func (q onePassQueue) ClaimNext(context.Context, worker.ClaimRequest) (*api.WorkerTask, error) {
	q.passed()
	return nil, worker.ErrNoPendingJobs
}

// maintain runs one maintenance pass over queue, as the engine's worker loop does.
func maintain(t *testing.T, queue *worker.SQLQueue, parent worker.OutcomeRecorder) {
	t.Helper()
	ctx, passed := context.WithCancel(t.Context())
	defer passed()
	poller := worker.NewLocalWorkerPoller(onePassQueue{SQLQueue: queue, passed: passed}, &contextExecutor{}, worker.DefaultWorkersConfig(), parent)
	if err := poller.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("poller: %v", err)
	}
}

// damageableColumns names every column of a running job that a stored value can damage, with that
// value. Columns come from the table, so a new one is included.
func damageableColumns(t *testing.T) map[string]string {
	t.Helper()
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	rows, err := f.database.QueryContext(t.Context(), `SELECT name FROM pragma_table_info('worker_jobs') WHERE upper(type) = 'TEXT'`)
	testutil.FailErr(t, "read the table", err)
	columns, err := scanNames(rows)
	testutil.FailErr(t, "read the columns", err)
	found := map[string]string{}
	for _, column := range columns {
		var was sql.NullString
		testutil.FailErr(t, "read "+column, f.database.QueryRowContext(t.Context(), `SELECT `+column+` FROM worker_jobs WHERE id = ?`, task.ID).Scan(&was))
		for _, value := range []string{`{"mode":7,"code":7,"status":7}`, "yesterday", "/elsewhere"} {
			if _, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET `+column+` = ? WHERE id = ?`, value, task.ID); err != nil {
				continue // the table refuses the value
			}
			_, _, err := f.engine.Queue.ReadTask(t.Context(), task.ID)
			var damaged *jobstate.DamagedError
			if errors.As(err, &damaged) {
				found[column] = value
			}
			_, err = f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET `+column+` = ? WHERE id IN (?, ?)`, was, task.ID, value)
			testutil.FailErr(t, "restore "+column, err)
		}
	}
	return found
}

func scanNames(rows *sql.Rows) ([]string, error) {
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// A worker whose engine ended while it ran, and whose job is damaged, is not shown as running for
// ever: its lost claim ends as failed, its changes are kept, and its coordinator hears why.
func TestTheLostClaimOfADamagedJobEndsAndIsTold(t *testing.T) {
	guidancetestsetup.Install()
	const edit = "unpromoted edit\n"
	columns := damageableColumns(t)
	for _, column := range []string{"files_json", "result_json", "failure_json", "scope_json", "lease_expires_at"} {
		if columns[column] == "" {
			t.Errorf("an unusable %s is read as if nothing were stored", column)
		}
	}
	for column, value := range columns {
		t.Run(column, func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMaterializedWorker()
			writeTreeFile(t, task.WorkspaceRoot, "app.txt", edit)
			testdbseed.InsertSession(t, f.database, "coord", testdbseed.DefaultProjectID)
			testdbseed.InsertSession(t, f.database, "child", testdbseed.DefaultProjectID)
			past := timelayout.Format(time.Now().UTC().Add(-time.Hour))
			_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET parent_session_id = 'coord', child_session_id = 'child', lease_expires_at = ? WHERE id = ?`, past, task.ID)
			testutil.FailErr(t, "let the claim expire", err)
			_, err = f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET `+column+` = ? WHERE id = ?`, value, task.ID)
			testutil.FailErr(t, "damage the job", err)

			f.boot()
			f.bindWorkspace(materializedSelector())
			queue := f.engine.Queue
			parent := newParentTranscript(queue)
			maintain(t, queue, parent) // ends the claim
			maintain(t, queue, parent) // delivers what ended

			var status, reason string
			testutil.FailErr(t, "read the job", f.database.QueryRowContext(t.Context(), `SELECT status, error FROM worker_jobs WHERE id = ?`, task.ID).Scan(&status, &reason))
			if status != string(api.WorkerStatusFailed) || !strings.Contains(reason, "is damaged") {
				t.Fatalf("the job is %s: %s", status, reason)
			}
			checkCard := func(label string) {
				t.Helper()
				if parent.card == nil || parent.card.Status != api.WorkerSummaryStatusFailed {
					t.Fatalf("%s: coordinator card = %+v", label, parent.card)
				}
				env, ok := workercompletion.ParseWorkerCompletionEnvelope(parent.card.Envelope)
				if !ok {
					t.Fatalf("%s: unparseable envelope: %s", label, parent.card.Envelope)
				}
				if !strings.Contains(env.Summary, "Could not read from the stopped worker's record:") {
					t.Fatalf("%s: summary missing unread parts: %q", label, env.Summary)
				}
				joinedRisk := strings.Join(env.Report.RemainingRisk, "\n")
				if !strings.Contains(joinedRisk, "is damaged") || !strings.Contains(joinedRisk, task.ID) {
					t.Fatalf("%s: remaining_risk = %v, want failure text for %s (%q)", label, env.Report.RemainingRisk, task.ID, reason)
				}
			}
			checkCard("first delivery")
			pending, err := queue.ListPendingOutcomes(t.Context())
			testutil.FailErr(t, "list outcomes", err)
			if len(pending) != 0 {
				t.Fatalf("still to deliver: %+v", pending)
			}

			// Redelivery must carry the same unread parts and failure text.
			parent.card = nil
			_, err = f.database.ExecContext(t.Context(), `DELETE FROM worker_outcome_deliveries WHERE worker_job_id = ?`, task.ID)
			testutil.FailErr(t, "clear worker_outcome_deliveries for redelivery", err)
			maintain(t, queue, parent)
			checkCard("redelivery")
			_, _ = f.engine.ReconcileWorkerSandboxes(t.Context(), []string{f.project})
			if got := f.keptChange(task, "app.txt"); got != edit {
				t.Fatalf("kept %q", got)
			}
		})
	}
}
