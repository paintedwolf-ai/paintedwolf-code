package session

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/owedresults/owedtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func newClosureGuardManager(t *testing.T, store progress.Store) *Host {
	t.Helper()
	mgr, _ := newClosureGuardHost(t)
	mgr.SetProgressStore(store)
	return mgr
}

func newClosureGuardHost(t *testing.T) (*Host, *store.Repositories) {
	t.Helper()
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	rejectFmt := guidance.NewStaticRejectFormatter(hints)
	mgr, sessionStore := newTestManager(t)
	testdbseed.InsertSession(t, sessionStore.DB(), "root-1", testdbseed.DefaultProjectID)
	mgr.SetRejectFormatter(rejectFmt)
	mgr.SetOARPipeline(testCoordinatorPreInvokePipeline(t), oar.NewRenderer(rejectFmt, nil))
	return mgr, sessionStore
}

func testCoordinatorPreInvokePipeline(t *testing.T) *oar.GuardPipeline {
	t.Helper()
	catalogPath := filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")
	testutil.FailErr(t, "install catalog", anchorcatalog.InstallFile(catalogPath))
	schemaDir := filepath.Join("..", "..", "..", "schemas")
	loader, err := oar.NewLoader(schemaDir)
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "oar.LoadStock", err)
	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorCoordinatorPreInvoke)
	return pipeline
}

// A finish that came while a step was open holds back a coordinator that has
// seen it and goes on without accounting for it, and nothing else.
func TestAShownFinishHoldsBackWorkUntilItIsAccountedFor(t *testing.T) {
	mgr, repositories := newClosureGuardHost(t)
	database := repositories.DB().(*db.Store)
	testdbseed.InsertWorkflowRun(t, database, "run-root-1", "root-1", testdbseed.DefaultProjectID)
	plan := progresstest.Over(database, progress.NewSQLStore(database, repositories))
	mgr.SetProgressStore(plan)
	rows := progresstest.SeedRows(t, plan, "root-1", progresstest.Item{Label: "step a"}, progresstest.Item{Label: "step b"}).Rows
	root, child := &api.Session{ID: "root-1"}, &api.Session{ID: "child-1", ParentSessionID: "root-1"}
	held := func(sess *api.Session, tool string) bool {
		t.Helper()
		snapshot, err := plan.Snapshot(t.Context(), "root-1")
		testutil.FailErr(t, "read the checklist", err)
		shown, err := mgr.Coordinator.ProgressClosure.Shown(t.Context(), "root-1")
		testutil.FailErr(t, "read the shown results", err)
		reject, blocked, err := mgr.ToolPolicy.Block(t.Context(), oar.AnchorCoordinatorPreInvoke, sess, tool, nil, func(gc *oar.GuardContext) error {
			guard.ObserveProgressReconciliationBeforeDispatch(sess, snapshot.OpenStepCount(), tool, shown, gc)
			return nil
		})
		testutil.FailErr(t, "evaluate "+tool, err)
		if !blocked {
			return false
		}
		if reject == nil || reject.Code() != policycode.ProgressReconciliationRequired {
			t.Fatalf("%s was refused with %v", tool, reject)
		}
		return true
	}
	want := func(when string, holds bool) {
		t.Helper()
		for _, tool := range []string{"workers.insert", "write"} {
			if held(root, tool) != holds {
				t.Fatalf("%s: %s held back = %v, want %v", when, tool, !holds, holds)
			}
		}
		if held(root, "read") || held(child, "workers.insert") {
			t.Fatalf("%s: a read or a worker was held back", when)
		}
	}

	want("before a finish", false)
	owedtest.Finish(t, database, "root-1", "first", "job-1")
	want("before a message shows the finish", false)
	owedtest.Show(t, database, "root-1", "message-1", "job-1")
	want("after a message showed it", true)
	progresstest.UpdateRows(t, plan, "root-1", progresstest.Change{ID: rows[0].ID, State: progresstest.State("done")})
	want("after an edit that does not account for it", true)
	testutil.FailErr(t, "account for the finish", db.InTx(t.Context(), database, nil, nil, func(_ *db.Queries, tx *sql.Tx) error {
		return mgr.WorkerRecords.AccountJobsTx(t.Context(), tx, []string{"job-1"})
	}))
	want("after accounting for it", false)
}
