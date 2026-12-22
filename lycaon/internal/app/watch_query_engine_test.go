package app

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/app/deviceidentity"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

func TestWireWatchQueryEngineAssemblyAndSecretScreening(t *testing.T) {
	ctx := t.Context()
	store, err := db.OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("db.OpenInMemory: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	if err != nil {
		t.Fatalf("BuildMatcher: %v", err)
	}
	b := &serveBuilder{
		startup:  startupBootstrap{ctx: ctx},
		storage:  persistence.Runtime{Database: store},
		identity: deviceidentity.Credentials{Token: "test-device-token"},
		settings: configuration.Runtime{SessionLimits: settings.DefaultSessionLimits()},
		security: &security.Runtime{Matcher: matcher},
	}

	eng, err := b.wireWatchQueryEngine()
	if err != nil {
		t.Fatalf("wireWatchQueryEngine: %v", err)
	}
	if eng == nil {
		t.Fatalf("expected non-nil queryengine.Engine")
	}

	// Verify RestoreFromStore succeeds against the live schema with real catalog & evaluator.
	restored, err := eng.RestoreFromStore(ctx)
	if err != nil {
		t.Fatalf("RestoreFromStore: %v", err)
	}
	if restored != 0 {
		t.Fatalf("expected 0 restored subscriptions on fresh DB, got %d", restored)
	}

	// Verify SQLRetainedBodyStore wired with b.security.Matcher screens secrets before persistence.
	retained := queryengine.NewSQLRetainedBodyStore(store, nil, func(text string) string {
		return b.security.Matcher.RedactString(ctx, text)
	})
	secret := "ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"
	handle, err := retained.StoreRetainedRows(ctx, "w-screen", "ref-1", []queryengine.Row{{
		Values:      []sqlshape.ParamValue{sqlshape.TextParam("token=" + secret)},
		Persistable: true,
	}}, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("StoreRetainedRows: %v", err)
	}
	loaded, err := retained.LoadRetainedRows(ctx, handle)
	if err != nil {
		t.Fatalf("LoadRetainedRows: %v", err)
	}
	if len(loaded) != 1 || loaded[0].Values[0].Text == "token="+secret {
		t.Fatalf("expected secret to be redacted by b.security.Matcher, got %q", loaded[0].Values[0].Text)
	}
}
