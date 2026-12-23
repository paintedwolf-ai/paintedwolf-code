package cost

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/db"
)

// ErrWatchAccounting blocks a further paid call when the charged run cannot
// be priced or recorded. In-flight calls may still complete.
var ErrWatchAccounting = errors.New("standing watch accounting unavailable, review pricing and usage before running again")

type RunSpend struct {
	RunID    string
	LimitUSD float64
	NanoUSD  int64
}

func ActiveWatchSpend(ctx context.Context, q db.DBTX, sessionID string) (RunSpend, error) {
	var spend RunSpend
	var missing bool
	err := q.QueryRowContext(ctx, `
 SELECT r.run_id,r.spend_limit_usd,coalesce(sum(c.estimated_nano_usd),0),coalesce(max(c.missing),0)
 FROM watch_billable_sessions s JOIN watch_runs r ON r.run_id=s.run_id
 LEFT JOIN watch_run_charges c ON c.run_id=r.run_id
 WHERE s.session_id=? AND r.allow_unpriced=0 GROUP BY r.run_id`, sessionID).Scan(&spend.RunID, &spend.LimitUSD, &spend.NanoUSD, &missing)
	if errors.Is(err, sql.ErrNoRows) {
		return RunSpend{}, nil
	}
	if err != nil {
		return RunSpend{}, fmt.Errorf("%w: %w", ErrWatchAccounting, err)
	}
	if missing || spend.LimitUSD <= 0 {
		return RunSpend{}, ErrWatchAccounting
	}
	return spend, nil
}

func (t *SQLTracker) checkWatchCall(ctx context.Context, q db.DBTX, evt UsageEvent) (bool, error) {
	required, _ := ctx.Value(requiredLedgerKey{}).(string)
	if evt.SessionID == "" && required != "" {
		return false, ErrWatchAccounting
	}
	if evt.SessionID == "" || t.NoCharge(evt.ProviderID, evt.Model) {
		return false, nil
	}
	spend, err := ActiveWatchSpend(ctx, q, evt.SessionID)
	if required != "" && required != spend.RunID {
		return false, ErrWatchAccounting
	}
	if err != nil || spend.LimitUSD == 0 {
		return false, err
	}
	if float64(spend.NanoUSD)/1e9 >= spend.LimitUSD {
		return false, fmt.Errorf("%w: run limit reached", ErrWatchAccounting)
	}
	est, err := t.Estimate(ctx, evt.ProviderID, evt.Model, TokenUsage{PromptTokens: 1000, CompletionTokens: 1000})
	if err != nil || est.Unpriced {
		return false, fmt.Errorf("%w: unpriced model %s", ErrWatchAccounting, evt.Model)
	}
	return true, nil
}

type requiredLedgerKey struct{}

func WithRequiredLedger(ctx context.Context, runID string) context.Context {
	return context.WithValue(ctx, requiredLedgerKey{}, runID)
}

// OpenReceipt keeps ordinary accounting best-effort. A charged watch
// requires a recorded call before the provider can run.
func OpenReceipt(ctx context.Context, dep any, evt UsageEvent) (string, error) {
	_, required := ctx.Value(requiredLedgerKey{}).(string)
	ledger, ok := dep.(CallLedger)
	if !ok {
		if required {
			return "", ErrWatchAccounting
		}
		return "", nil
	}
	if err := ledger.BeginCall(ctx, evt); err != nil {
		if required {
			return "", errors.Join(ErrWatchAccounting, err)
		}
		if errors.Is(err, ErrWatchAccounting) {
			return "", err
		}
		slog.WarnContext(ctx, "open llm call receipt", "call_id", evt.ID, "error", err)
		return "", nil
	}
	return evt.ID, nil
}
