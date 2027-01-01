package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
)

func TestCoordinatorWiringPreservesExistingOrderedRecovery(t *testing.T) {
	db := testdbfixture.Open(t, "recovery.db")
	b := &serveBuilder{
		startup:  startupBootstrap{ctx: t.Context(), recovery: bootrecovery.New()},
		sessions: &sessions.Runtime{Manager: session.NewHost(store.NewSQL(db), session.Models{Limits: settings.DefaultSessionLimits()}, nil)},
		security: &security.Runtime{}, boards: &boards.Runtime{}, workerRuntime: &workerruntime.Runtime{Queue: worker.NewSQLServices(db, 1).Queue},
	}
	b.execution.Host = &toolhost.Runtime{Registry: tools.NewDefaultRegistry(), Commands: &toolhost.CommandServices{}}
	order := []string{"tool-invocations", "command-output-publications", "agent-wait-leases"}
	var called []string
	for i, name := range order {
		entry := bootrecovery.Entry{Name: name, Phase: bootrecovery.PhaseServe, Kind: bootrecovery.KindReconcile, Run: func(context.Context) error {
			called = append(called, name)
			return nil
		}}
		if i > 0 {
			entry.After = []string{order[i-1]}
		}
		testutil.FailErr(t, "install recovery dependency", b.registerRecovery(entry))
	}
	if err := b.wireCoordinatorRuntime(); err == nil {
		t.Fatal("coordinator accepted conflicting recovery ownership")
	}
	report, err := b.startup.recovery.Run(t.Context(), bootrecovery.PhaseServe)
	testutil.FailErr(t, "run retained recovery", err)
	testutil.FailErr(t, "settle retained dependencies", report.Err())
	if !slices.Equal(called, order) {
		t.Fatalf("original recovery order = %v, want %v", called, order)
	}
}

// A staged restore that cannot be applied leaves its marker on disk and fails
// the same way on every relaunch. Without recovery mode the person sees the
// generic offline stop, whose only actions are retry and report bundle, and no
// retry can ever clear the marker.
func TestBuildRecoveryModeWhenAStagedRestoreCannotBeApplied(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	t.Setenv("LYCAON_TEST", "1")

	cfg := recoveryTestConfig(t)
	configDir := filepath.Dir(cfg.DBPath)
	store, err := db.Open(cfg.DBPath)
	testutil.FailErr(t, "seed store", err)
	_, err = backup.StageFreshStart(t.Context(), backup.FreshStartOpts{
		ConfigDir: configDir, DBPath: cfg.DBPath, SQLDB: store, AppVersion: "test",
	})
	testutil.FailErr(t, "stage fresh start", err)
	testutil.FailErr(t, "close store", store.Shutdown(t.Context()))

	// The latch the fresh start deletes is a non-empty directory, so the apply
	// cannot finish.
	onboarding := filepath.Join(configDir, filepath.FromSlash(localdata.FirstRunOnboardingRelPath()))
	testutil.FailErr(t, "seed blocked delete", os.MkdirAll(onboarding, 0o700))
	testutil.FailErr(t, "seed blocked delete child",
		os.WriteFile(filepath.Join(onboarding, "child"), []byte("x"), 0o600))

	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "Build recovery", err)
	t.Cleanup(func() { _ = app.Close() })

	body := getHealth(t, app.Server)
	if body["status"] != "recovery" {
		t.Fatalf("health = %#v, want recovery mode so restore and start fresh are reachable", body)
	}
}
