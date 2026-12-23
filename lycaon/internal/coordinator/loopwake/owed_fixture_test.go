package loopwake

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
)

// owedLedger stands in for the stored rows: a result stays owed until a turn or
// a resumed wait shows it.
type owedLedger struct {
	mu   sync.Mutex
	open map[string][]OwedResult
}

// trackOwed adds a ledger to deps whose turns are already set.
func trackOwed(deps *LoopDeps) *owedLedger {
	ledger := &owedLedger{open: map[string][]OwedResult{}}
	deps.OwedResults = func(_ context.Context, sessionID string) ([]OwedResult, error) {
		ledger.mu.Lock()
		defer ledger.mu.Unlock()
		return append([]OwedResult(nil), ledger.open[sessionID]...), nil
	}
	if run := deps.RunPrompt; run != nil {
		deps.RunPrompt = func(ctx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			ledger.show(in.SessionID)
			return run(ctx, in)
		}
	}
	if resume := deps.RunWaitResume; resume != nil {
		deps.RunWaitResume = func(ctx context.Context, sessionID string, delivery WaitDelivery) (*promptresult.Result, error) {
			ledger.show(sessionID)
			return resume(ctx, sessionID, delivery)
		}
	}
	return ledger
}

func (l *owedLedger) show(sessionID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.open, sessionID)
}

func (l *owedLedger) finish(t *testing.T, loop *LoopEngine, sessionID string, result OwedResult) {
	t.Helper()
	l.mu.Lock()
	l.open[sessionID] = append(l.open[sessionID], result)
	l.mu.Unlock()
	testutil.FailErr(t, "ask for the owed turn", loop.Owed.Ask(context.WithoutCancel(t.Context()), sessionID))
}

func finishedWorker(jobID string) OwedResult {
	return OwedResult{Wake: anchor.WorkerTaskFinished, Subject: jobID, EndsWait: true, StartsTurn: true}
}

func finishedScan(scanID string) OwedResult {
	return OwedResult{Wake: anchor.ScanFinished, Subject: scanID, EndsWait: true, StartsTurn: true}
}
