package app

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A finished task is told to its session once, with the same facts, whether
// its first delivery completes or the host stops on either side of the commit.
func TestProductionPresentationRecoveryCrashWindowsAndKickSettlement(t *testing.T) {
	setupanchor.Install()
	ctx := t.Context()
	database := testdbfixture.Open(t, "app-presentation-recovery.db")
	for _, id := range []string{"coord-app", "coord-restart", "coord-other"} {
		testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
	}
	transcript := &sqlTranscript{database: database}
	finishedAt := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)
	scan := api.CodeScan{
		ID: "scan-real-1", Status: api.CodeScanStatusComplete,
		Categories: []api.ScanCategory{api.ScanCategorySecurity}, FindingsCount: 7,
	}
	legTask := api.WorkerTask{ID: "job-leg-1", ParentSessionID: "coord-app", LegID: "leg-distinct-9", Status: api.WorkerStatusComplete, CompletedAt: &finishedAt}
	terminalTask := api.WorkerTask{ID: "job-terminal-1", ParentSessionID: "coord-app", Status: api.WorkerStatusComplete, CompletedAt: &finishedAt}
	first := newPresentationHost(t, database, transcript, testTasks{legTask.ID: legTask, terminalTask.ID: terminalTask})
	readMessage := func(id string) (content, signal string) {
		t.Helper()
		testutil.FailErr(t, "read committed message", database.QueryRowContext(ctx,
			`SELECT content, host_signal_id FROM messages WHERE id = ?`, id).Scan(&content, &signal))
		return content, signal
	}
	sleep := func(h *presentationHost) {
		h.rt.CoordinatorLoop().Waits.EnterSleep(ctx, "coord-app", time.Now().UTC().Add(time.Minute), "wait scan",
			[]loopwake.WaitTrigger{loopwake.WaitTriggerScanDone}, nil, loopwake.SleepMoverHost)
	}

	// First delivery reserves before the turn and settles with the message.
	const scanKey = "task:scan_done:scan-real-1"
	sleep(first)
	testutil.FailErr(t, "finish scan", first.scans.FinishedErr(ctx, scan))
	first.turnsDone(ctx)
	if row := readPresentation(t, database, "coord-app", scanKey); row.state != "reserved" || messageCount(t, database, "coord-app") != 0 {
		t.Fatalf("before the turn = %+v", row)
	}
	testutil.FailErr(t, "deliver scan", first.guidance.DeliverPending(ctx, "coord-app"))
	scanMessage := questionledgers.DeterministicPresentationMessageID("coord-app", scanKey)
	if row := readPresentation(t, database, "coord-app", scanKey); row.state != "presented" || row.receipt != scanMessage || messageCount(t, database, "coord-app") != 1 {
		t.Fatalf("after the turn = %+v", row)
	}
	firstScan := first.recorded()[0].Envelope
	if firstScan.ScanID != scan.ID || firstScan.ScanStatus != string(scan.Status) || firstScan.ScanCategories != "security" ||
		firstScan.ScanFindingsCount != 7 || firstScan.PresentationClaim == nil || firstScan.PresentationClaim.ClaimGeneration != 1 {
		t.Fatalf("first scan envelope = %+v", firstScan)
	}
	scanContent, scanSignal := readMessage(scanMessage)
	if scanSignal != string(anchor.ScanFinished) || scanContent == "" || strings.HasPrefix(scanContent, "[host:") {
		t.Fatalf("first scan message = signal %q content %q", scanSignal, scanContent)
	}

	type workerCase struct {
		kind    questionledgers.TaskPresentationKind
		task    api.WorkerTask
		inform  anchor.ID
		subject string
		first   anchor.Envelope
		content string
	}
	workerCases := []*workerCase{
		{kind: questionledgers.TaskPresentationWorkerLeg, task: legTask, inform: anchor.LegFinished, subject: legTask.LegID},
		{kind: questionledgers.TaskPresentationWorkerTerminal, task: terminalTask, inform: anchor.WorkerTaskFinished, subject: terminalTask.ID},
	}
	checkWorkerInform := func(label string, tc *workerCase, got recordedInform, generation int64) {
		t.Helper()
		claim := got.Envelope.PresentationClaim
		legID, _ := got.Envelope.Vars["leg_id"].(string)
		if got.Inform != tc.inform || got.Envelope.Subject != tc.subject || legID != tc.task.LegID ||
			got.Envelope.CompletedAt == nil || !got.Envelope.CompletedAt.Equal(finishedAt) ||
			claim == nil || claim.OccurrenceKey != workerOccurrenceKey(tc.kind, tc.task) || claim.ClaimGeneration != generation {
			t.Fatalf("%s %s = %+v claim %+v", label, tc.kind, got, claim)
		}
	}
	for i, tc := range workerCases {
		key := workerOccurrenceKey(tc.kind, tc.task)
		testutil.FailErr(t, "finish "+key, first.workers.OnWorkerComplete(ctx, tc.task.ID, api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
		first.turnsDone(ctx)
		testutil.FailErr(t, "deliver "+key, first.guidance.DeliverPending(ctx, "coord-app"))
		id := questionledgers.DeterministicPresentationMessageID("coord-app", key)
		if row := readPresentation(t, database, "coord-app", key); row.state != "presented" || row.receipt != id || messageCount(t, database, "coord-app") != 2+i {
			t.Fatalf("%s = %+v", key, row)
		}
		inform := first.recorded()[i+1]
		checkWorkerInform("first", tc, inform, 1)
		tc.first = inform.Envelope
		var signal string
		if tc.content, signal = readMessage(id); signal != string(tc.inform) || tc.content == "" {
			t.Fatalf("first %s message = signal %q content %q", key, signal, tc.content)
		}
	}

	// A receipt answers for its own session and kind only.
	for _, other := range []struct{ session, task string }{{"coord-other", "scan_done:scan-real-1"}, {"coord-app", "worker_terminal:scan-real-1"}} {
		occ := questionledgers.OccurrenceIdentity{Kind: "task", TaskID: other.task}
		if _, ok, err := lookupDurableDestinationAdmission(ctx, database, other.session, occ); err != nil || ok {
			t.Fatalf("lookup %+v = (%v, %v)", other, ok, err)
		}
	}

	// The message commits but its record fails. The turn keeps the message, and
	// a restarted host settles the reservation from it without a second one.
	const gapKey = "task:scan_done:scan-crash-gap"
	first.failSettlement.Store(true)
	sleep(first)
	testutil.FailErr(t, "finish scan before the crash", first.scans.FinishedErr(ctx, api.CodeScan{ID: "scan-crash-gap", Status: api.CodeScanStatusComplete}))
	first.turnsDone(ctx)
	testutil.FailErr(t, "deliver scan before the crash", first.guidance.DeliverPending(ctx, "coord-app"))
	if row := readPresentation(t, database, "coord-app", gapKey); row.state != "reserved" || messageCount(t, database, "coord-app") != 4 {
		t.Fatalf("message without its record = %+v", row)
	}
	testutil.FailErr(t, "next turn", first.guidance.DeliverPending(ctx, "coord-app"))

	restarted := newPresentationHost(t, database, transcript, testTasks{})
	restarted.turnsOpen.Store(true)
	var surfaced int
	restarted.redelivery.OnError = func(error) { surfaced++ }
	testutil.FailErr(t, "pass after the crash", restarted.redelivery.Pass(ctx))
	restarted.turnsDone(ctx)
	gapMessage := questionledgers.DeterministicPresentationMessageID("coord-app", gapKey)
	if row := readPresentation(t, database, "coord-app", gapKey); row.state != "presented" || row.receipt != gapMessage ||
		messageCount(t, database, "coord-app") != 4 || restarted.turns.Load() != 0 {
		t.Fatalf("settled from the message = %+v turns=%d", row, restarted.turns.Load())
	}

	// A restarted host refuses facts it cannot read or that are not the reserved
	// task's, then opens a turn with first delivery's own envelope and message.
	refuse := func(label, key string, pass func() error, delivered int) {
		t.Helper()
		if err := pass(); err == nil {
			t.Fatalf("%s: pass accepted it", label)
		}
		restarted.turnsDone(ctx)
		if row := readPresentation(t, database, "coord-restart", key); row.state != "reserved" || row.generation != 1 ||
			messageCount(t, database, "coord-restart") != delivered || len(restarted.recorded()) != delivered {
			t.Fatalf("%s = %+v, informs %d", label, row, len(restarted.recorded()))
		}
	}
	recover := func(label, key string, delivered int) (content, signal string) {
		t.Helper()
		testutil.FailErr(t, "recover "+label, restarted.redelivery.Pass(ctx))
		restarted.turnsDone(ctx)
		id := questionledgers.DeterministicPresentationMessageID("coord-restart", key)
		if row := readPresentation(t, database, "coord-restart", key); row.state != "presented" || row.generation != 2 || row.receipt != id ||
			messageCount(t, database, "coord-restart") != delivered || restarted.turns.Load() != int64(delivered) {
			t.Fatalf("recovered %s = %+v, turns %d", label, row, restarted.turns.Load())
		}
		return readMessage(id)
	}

	restartScanKey := reserveAbandoned(t, database, questionledgers.TaskPresentationScanDone, scan.ID, "coord-restart")
	wrong := scan
	wrong.ID = "scan-wrong-999"
	for label, lookup := range map[string]func(context.Context, string) (*api.CodeScan, error){
		"failed scan lookup": func(context.Context, string) (*api.CodeScan, error) { return nil, errors.New("scan store unavailable") },
		"wrong scan":         func(context.Context, string) (*api.CodeScan, error) { return &wrong, nil },
	} {
		restarted.scans.ScanLookup = lookup
		refuse(label, restartScanKey, func() error { return restarted.redelivery.Pass(ctx) }, 0)
	}
	restarted.scans.ScanLookup = func(context.Context, string) (*api.CodeScan, error) { return &scan, nil }
	if content, signal := recover("scan", restartScanKey, 1); content != scanContent || signal != scanSignal {
		t.Fatalf("recovered scan message = signal %q content %q, first %q %q", signal, content, scanSignal, scanContent)
	}
	recoveredScan := restarted.recorded()[0].Envelope
	recoveredScan.PresentationClaim, firstScan.PresentationClaim = nil, nil
	if !reflect.DeepEqual(recoveredScan, firstScan) {
		t.Fatalf("recovered scan envelope = %+v, first %+v", recoveredScan, firstScan)
	}

	lookup := restarted.workers.TaskLookup
	for i, tc := range workerCases {
		task := tc.task
		task.ParentSessionID = "coord-restart"
		key := reserveAbandoned(t, database, tc.kind, questionledgers.WorkerCompletionID(task.ID, task.CompletedAt), "coord-restart")
		for label, change := range map[string]func(*api.WorkerTask) error{
			"failed lookup": func(*api.WorkerTask) error { return errors.New("worker task store unavailable") },
			"wrong parent":  func(task *api.WorkerTask) error { task.ParentSessionID = "coord-other"; return nil },
			"wrong task":    func(task *api.WorkerTask) error { task.ID = "job-wrong-999"; return nil },
		} {
			restarted.workers.TaskLookup = func(context.Context, string) (*api.WorkerTask, error) {
				changed := task
				err := change(&changed)
				return &changed, err
			}
			refuse(string(tc.kind)+" "+label, key, func() error { return restarted.redelivery.Pass(ctx) }, i+1)
		}
		restarted.workers.TaskLookup = lookup
		restarted.tasks[task.ID] = task
		content, signal := recover(string(tc.kind), key, i+2)
		inform := restarted.recorded()[i+1]
		checkWorkerInform("recovered", tc, inform, 2)
		recovered, original := inform.Envelope, tc.first
		recovered.PresentationClaim, original.PresentationClaim = nil, nil
		if !reflect.DeepEqual(recovered, original) || signal != string(tc.inform) || content != tc.content {
			t.Fatalf("recovered %s = %+v signal %q content %q, first %+v %q", tc.kind, recovered, signal, content, original, tc.content)
		}
	}

	// A store failure is surfaced.
	before := surfaced
	testutil.FailErr(t, "close db", database.Close())
	if err := restarted.redelivery.Pass(ctx); err == nil || surfaced != before+1 {
		t.Fatalf("pass over a closed store = %v, surfaced %d", err, surfaced-before)
	}
}
