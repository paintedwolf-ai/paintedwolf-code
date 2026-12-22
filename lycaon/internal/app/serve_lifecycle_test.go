package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Boot recovery runs first and structural reconcile precedes every cleanup
// that waits on the integrity audit.
func TestServeRunnerOrderPutsRecoveryBeforeMaintenance(t *testing.T) {
	seen := map[string]bool{}
	for _, name := range serveRunnerOrder {
		if seen[name] {
			t.Fatalf("serveRunnerOrder lists %q twice", name)
		}
		seen[name] = true
	}
	if len(serveRunnerOrder) == 0 || serveRunnerOrder[0] != "boot-recovery" {
		t.Fatalf("serveRunnerOrder = %v, want boot-recovery first", serveRunnerOrder)
	}
	reconcile := slices.Index(serveRunnerOrder, "store-coupled-reconcile")
	if reconcile < 0 {
		t.Fatal("serveRunnerOrder has no structural reconcile")
	}
	maintenance := 0
	for index, name := range serveRunnerOrder {
		if name == "store-coupled-reconcile" || !cleanupRequiresIntegrity(name) {
			continue
		}
		maintenance++
		if index < reconcile {
			t.Errorf("maintenance runner %q starts before structural reconcile", name)
		}
	}
	if maintenance == 0 {
		t.Fatal("no maintenance runner waits on the integrity audit")
	}
}

func buildServeAppForTest(t *testing.T) *ServeApp {
	t.Helper()
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build", err)
	t.Cleanup(func() { testutil.FailErr(t, "close", app.Close()) })
	return app
}

// A built app registers its runners in serveRunnerOrder.
func TestBuiltAppRegistersRunnersInServeOrder(t *testing.T) {
	app := buildServeAppForTest(t)
	last := -1
	for _, runner := range app.runners.runners {
		index := slices.Index(serveRunnerOrder, runner.name)
		if index <= last {
			t.Fatalf("runner %q registered out of serveRunnerOrder", runner.name)
		}
		last = index
	}
	if len(app.runners.runners) < 2 || app.runners.runners[0].name != "boot-recovery" {
		t.Fatalf("registered runners start with %+v, want boot-recovery among several", app.runners.runners)
	}
}

// Session runtime resources, which may still write durable state, close
// before the database.
func TestBuiltAppClosesDurableStateLast(t *testing.T) {
	app := buildServeAppForTest(t)
	order := app.resources.lifecycle.Tracked(resourcelifecycle.DeviceScope())
	database := slices.Index(order, "database")
	if database < 0 {
		t.Fatalf("release order %v has no database", order)
	}
	for _, name := range []string{"session-host", "held-calls", "background-processes", "llm-service", "mcp", "event-outbox", "event-publisher"} {
		index := slices.Index(order, name)
		if index < 0 {
			t.Errorf("release order has no %s (order %v)", name, order)
		} else if index > database {
			t.Errorf("%s releases after the database (order %v)", name, order)
		}
	}
}

// Every resource whose work posts changes or ensures watched roots declares the
// watcher lifetime, and releases before it.
func TestBuiltAppRetiresWatchersAfterTheirProducers(t *testing.T) {
	app := buildServeAppForTest(t)
	scope := resourcelifecycle.DeviceScope()
	order := app.resources.lifecycle.Tracked(scope)
	watchers := slices.Index(order, string(repochange.WatcherLifetimeResource))
	if watchers < 0 {
		t.Fatalf("release order %v has no watcher lifetime", order)
	}
	producers := app.resources.lifecycle.DependentsOf(scope, repochange.WatcherLifetimeResource)
	if len(producers) == 0 {
		t.Fatal("no resource declares the watcher lifetime as a dependency")
	}
	for _, name := range producers {
		if slices.Index(order, name) > watchers {
			t.Errorf("%s releases after the watcher lifetime (order %v)", name, order)
		}
	}
}

// An engine that watches a project root and has a change pending when it shuts
// down releases every producer before the watcher lifetime refuses its work.
func TestEngineShutdownLeavesNoChangeAfterWatcherRetirement(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	const token = "lifecycle-token"
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", token)
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build", err)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = app.Close()
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	testutil.FailErr(t, "start runners", app.startRunners(ctx))
	server := httptest.NewServer(app.Server)
	defer server.Close()

	root := t.TempDir()
	testutil.FailErr(t, "seed project file", os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600))
	payload, err := json.Marshal(map[string]any{"roots": []map[string]any{{"path": root}}})
	testutil.FailErr(t, "encode project", err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/projects", bytes.NewReader(payload))
	testutil.FailErr(t, "project request", err)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	testutil.FailErr(t, "create project", err)
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	testutil.FailErr(t, "read project response", err)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/projects status = %d (body=%s)", response.StatusCode, body)
	}
	repochange.EnsureRoot(t.Context(), root)
	testutil.WaitFor(t, "the project root is watched", func() bool { return repochange.Coverage(root).Watching })

	refusals := countRetiredWatcherRefusals(t)
	testutil.FailErr(t, "write pending change", os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600))
	repochange.NotifyWorktreeDebounced(t.Context(), root, []string{"main.go"}, repochange.SourceMutation)
	cancel()
	server.Close()
	closed = true
	testutil.FailErr(t, "close", app.Close())
	if n := refusals.Load(); n != 0 {
		t.Fatalf("shutdown refused %d worktree changes after watcher retirement; a producer releases after the watcher lifetime without declaring it", n)
	}
}

// countRetiredWatcherRefusals counts log records whose reason attribute names
// a change refused after watcher retirement, for the rest of the test.
func countRetiredWatcherRefusals(t *testing.T) *atomic.Int64 {
	t.Helper()
	previous := slog.Default()
	counter := &refusalCounter{inner: previous.Handler(), count: &atomic.Int64{}}
	slog.SetDefault(slog.New(counter))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return counter.count
}

type refusalCounter struct {
	inner slog.Handler
	attrs []slog.Attr
	count *atomic.Int64
}

func (h *refusalCounter) Enabled(context.Context, slog.Level) bool { return true }

func (h *refusalCounter) Handle(ctx context.Context, record slog.Record) error {
	refused := slices.ContainsFunc(h.attrs, isRetiredWatcherRefusal)
	record.Attrs(func(attr slog.Attr) bool {
		refused = refused || isRetiredWatcherRefusal(attr)
		return !refused
	})
	if refused {
		h.count.Add(1)
	}
	if !h.inner.Enabled(ctx, record.Level) {
		return nil
	}
	return h.inner.Handle(ctx, record)
}

func (h *refusalCounter) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &refusalCounter{inner: h.inner.WithAttrs(attrs), attrs: append(slices.Clone(h.attrs), attrs...), count: h.count}
}

func (h *refusalCounter) WithGroup(name string) slog.Handler {
	return &refusalCounter{inner: h.inner.WithGroup(name), attrs: h.attrs, count: h.count}
}

func isRetiredWatcherRefusal(attr slog.Attr) bool {
	return attr.Key == "reason" && attr.Value.String() == repochange.RetiredWatcherRefusal
}

// Boot recovery is the first startup runner of an app whose approval gate
// sealed during Build, and its serve phase settles on the wired app.
func TestBootRecoveryRunsOnTheSealedApp(t *testing.T) {
	app := buildServeAppForTest(t)
	if len(app.runners.runners) == 0 {
		t.Fatal("built app registered no runners")
	}
	first := app.runners.runners[0]
	if first.name != "boot-recovery" || first.mode != runnerStartupOnce {
		t.Fatalf("first runner = %s (mode %d), want startup-once boot-recovery", first.name, first.mode)
	}
	testutil.FailErr(t, "run serve-phase recovery", first.run(t.Context()))
}

// A descriptor listener returns net.ErrClosed if shutdown reaches it before
// the HTTP server's first Accept. A live context still reports a closed listener.
func TestServeHTTPDistinguishesCanceledAndUnexpectedListenerClose(t *testing.T) {
	t.Run("canceled before accept", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		listener, err := descriptors.Process().Listen(ctx, "tcp", "127.0.0.1:0")
		testutil.FailErr(t, "bind listener", err)
		cancel()
		testutil.FailErr(t, "serve canceled listener", serveHTTP(ctx, &http.Server{}, listener))
	})
	t.Run("unexpected listener close", func(t *testing.T) {
		ctx := t.Context()
		listener, err := descriptors.Process().Listen(ctx, "tcp", "127.0.0.1:0")
		testutil.FailErr(t, "bind listener", err)
		testutil.FailErr(t, "close listener", listener.Close())
		if err := serveHTTP(ctx, &http.Server{}, listener); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("serve closed listener with live context = %v, want net.ErrClosed", err)
		}
	})
}
