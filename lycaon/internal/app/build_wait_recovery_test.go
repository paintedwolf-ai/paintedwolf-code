package app

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/app/persistence"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWireWaitRecoveryOrdersLiveOutputViewsAfterSessionViewsAndBeforeWaitLeases(t *testing.T) {
	database := testdbfixture.Open(t, filepath.Join(t.TempDir(), "recovery.db"))
	reg := bootrecovery.New()
	b := &serveBuilder{
		startup: startupBootstrap{ctx: t.Context(), recovery: reg},
		storage: persistence.Runtime{
			Database:  database,
			Directory: t.TempDir(),
			Sessions:  sessionstore.NewSQL(database),
		},
	}
	store := &awaitstore.Store{DB: database}
	testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, store))

	report, err := reg.Run(t.Context(), bootrecovery.PhaseServe)
	testutil.FailErr(t, "run serve recovery", err)
	if degraded := report.Degraded(); len(degraded) != 0 {
		t.Fatalf("degraded recovery outcomes = %+v, want none", degraded)
	}

	gotOrder := make([]string, 0, len(report.Outcomes))
	for _, outcome := range report.Outcomes {
		gotOrder = append(gotOrder, outcome.Name)
	}
	wantOrder := []string{"session-output-views", "live-output-views", "agent-wait-leases"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("serve recovery order = %v, want %v", gotOrder, wantOrder)
	}
}

func TestWireWaitRecoveryLiveOutputViewsFailsClosedOnOperationalErrors(t *testing.T) {
	t.Run("context_canceled_fails_recovery", func(t *testing.T) {
		database := testdbfixture.Open(t, filepath.Join(t.TempDir(), "recovery.db"))
		testdbseed.InsertProject(t, database, "proj-cancel")
		testdbseed.InsertSession(t, database, "sess-cancel", "proj-cancel")

		reg := bootrecovery.New()
		b := &serveBuilder{
			startup: startupBootstrap{ctx: t.Context(), recovery: reg},
			storage: persistence.Runtime{
				Database:  database,
				Directory: t.TempDir(),
				Sessions:  sessionstore.NewSQL(database),
			},
		}
		testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, &awaitstore.Store{DB: database}))

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		report, _ := reg.Run(ctx, bootrecovery.PhaseServe)
		if report.Err() == nil {
			t.Fatal("expected canceled recovery to return unsettled error")
		}
		var viewsCanceled, liveBlocked, leasesBlocked bool
		for _, outcome := range report.Outcomes {
			if outcome.Name == "session-output-views" && outcome.Degraded() && errors.Is(outcome.Err, context.Canceled) {
				viewsCanceled = true
			}
			if outcome.Name == "live-output-views" && outcome.Skipped() {
				liveBlocked = true
			}
			if outcome.Name == "agent-wait-leases" && outcome.Skipped() {
				leasesBlocked = true
			}
		}
		if !viewsCanceled || !liveBlocked || !leasesBlocked {
			t.Fatalf("expected canceled session-output-views to block live-output-views and agent-wait-leases, outcomes=%+v", report.Outcomes)
		}
	})

	t.Run("operational_directory_error_fails_recovery_and_blocks_wait_leases", func(t *testing.T) {
		database := testdbfixture.Open(t, filepath.Join(t.TempDir(), "recovery.db"))
		testdbseed.InsertProject(t, database, "proj-op")
		testdbseed.InsertSession(t, database, "sess-op", "proj-op")

		reg := bootrecovery.New()
		b := &serveBuilder{
			startup: startupBootstrap{ctx: t.Context(), recovery: reg},
			storage: persistence.Runtime{
				Database:  database,
				Directory: t.TempDir(),
				Sessions:  sessionstore.NewSQL(database),
			},
		}
		testutil.FailErr(t, "wireWaitRecovery", b.wireWaitRecovery(nil, &awaitstore.Store{DB: database}))

		report, _ := reg.Run(t.Context(), bootrecovery.PhaseServe)
		var liveFailed, leasesSkipped bool
		for _, outcome := range report.Outcomes {
			if outcome.Name == "live-output-views" && outcome.Degraded() {
				liveFailed = true
			}
			if outcome.Name == "agent-wait-leases" && outcome.Skipped() {
				leasesSkipped = true
			}
		}
		if !liveFailed {
			t.Fatalf("expected live-output-views to fail on operational error, outcomes=%+v", report.Outcomes)
		}
		if !leasesSkipped {
			t.Fatalf("expected agent-wait-leases to be skipped after live-output-views failure, outcomes=%+v", report.Outcomes)
		}
	})
}
