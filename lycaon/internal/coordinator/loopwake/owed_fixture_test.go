package loopwake

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
)

// owedLedger stands in for the stored rows: a result stays owed until a turn or
// a resumed wait shows it.
type owedLedger struct {
	mu    sync.Mutex
	open  map[string][]OwedResult
	shown []string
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
	for _, result := range l.open[sessionID] {
		l.shown = append(l.shown, result.Subject)
	}
	delete(l.open, sessionID)
}

// assertShown fails unless exactly the subjects were shown, each once.
func (l *owedLedger) assertShown(t *testing.T, subjects ...string) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if !slices.Equal(l.shown, subjects) {
		t.Fatalf("shown %v, want %v", l.shown, subjects)
	}
}

func (l *owedLedger) finish(t *testing.T, loop *LoopEngine, sessionID string, result OwedResult) {
	t.Helper()
	l.mu.Lock()
	l.open[sessionID] = append(l.open[sessionID], result)
	l.mu.Unlock()
	loop.Owed.Ask(context.WithoutCancel(t.Context()), sessionID)
}

func finishedWorker(jobID string) OwedResult {
	return OwedResult{Wake: anchor.WorkerTaskFinished, Subject: jobID, EndsWait: true, StartsTurn: true}
}

func finishedScan(scanID string) OwedResult {
	return OwedResult{Wake: anchor.ScanFinished, Subject: scanID, EndsWait: true, StartsTurn: true}
}
