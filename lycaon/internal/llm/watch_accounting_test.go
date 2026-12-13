package llm

import (
	"errors"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"testing"
)

type dollarCall struct{}

func (dollarCall) EstimateCost(string, string, cost.TokenUsage) (cost.CostEstimate, error) {
	return cost.CostEstimate{EstimatedUSD: 1, Currency: "USD"}, nil
}
func (dollarCall) NoCharge(string, string) bool { return false }

func TestWH07ProviderRequiresAttributedReceiptBeforeDispatch(t *testing.T) {
	ctx := t.Context()
	db := testdbfixture.Open(t, "watch-provider.db")
	project := testdbseed.DefaultProjectID
	testdbseed.InsertSession(t, db, "root", project)
	testdbseed.InsertChildSession(t, db, "child", "root")
	testdbseed.InsertWorkerJob(t, db, "work", "child")
	_, err := db.ExecContext(ctx, `INSERT INTO watch_runs(run_id,watch_id,project_id,run_key,status,session_id,scheduled_for,created_at)
 VALUES('first','removed',?,'manual:first','running','root','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`, project)
	testutil.FailErr(t, "admitted execution", err)
	_, err = db.ExecContext(ctx, "UPDATE worker_jobs SET status='running',parent_session_id='root' WHERE id='work'")
	testutil.FailErr(t, "start worker", err)
	provider := &costUsageProvider{stubCuratorProvider: stubCuratorProvider{id: "lite", responses: []string{"summary"}}, usage: modelcall.TokenUsage{PromptTokens: 100, CompletionTokens: 10}}
	r := newTestRegistrySummarizer(t, provider)
	invoke := func(id, parent string) error {
		callCtx := curationctx.WithSession(cost.WithRequiredLedger(ctx, "first"), curationctx.Session{SessionID: id, ParentSessionID: parent, ProjectID: project})
		_, err := r.completeUtility(callCtx, provider, "lite", modelcall.CompletionRequest{Model: "lite"})
		return err
	}
	if err := invoke("root", ""); !errors.Is(err, cost.ErrWatchAccounting) || provider.calls != 0 {
		t.Fatalf("missing ledger calls=%d err=%v", provider.calls, err)
	}
	r.Cost = cost.NewSQLTracker(db, dollarCall{})
	testutil.FailErr(t, "coordinator provider", invoke("root", ""))
	if err := invoke("child", "root"); !errors.Is(err, cost.ErrWatchAccounting) || provider.calls != 1 {
		t.Fatalf("unrelated worker calls=%d err=%v", provider.calls, err)
	}
	_, err = db.ExecContext(ctx, "INSERT INTO watch_run_workers(job_id,run_id) VALUES('work','first')")
	testutil.FailErr(t, "bind worker", err)
	testutil.FailErr(t, "worker provider", invoke("child", "root"))
	if err := invoke("root", ""); !errors.Is(err, cost.ErrWatchAccounting) || provider.calls != 2 {
		t.Fatalf("ceiling calls=%d err=%v", provider.calls, err)
	}
	spend, err := cost.ActiveWatchSpend(ctx, db, "root")
	if err != nil || spend.NanoUSD != 2_000_000_000 {
		t.Fatalf("ledger %+v, %v", spend, err)
	}
}
