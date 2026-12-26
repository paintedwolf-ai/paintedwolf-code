//go:build unix

package app

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/hostlock"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/startupprotocol"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	releaseChat  = "00000000-0000-4000-8000-0000000000c1"
	releaseValue = "orchard-release-secret-7d20"
)

// releaseConfig describes a host whose store holds one chat with an unscreened message.
func releaseConfig(t *testing.T) configuration.Config {
	t.Helper()
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build matcher", err)
	cfg.TestSecretMatcher = matcher
	database, err := db.Open(cfg.DBPath)
	testutil.FailErr(t, "open store", err)
	testdbseed.InsertSession(t, database, releaseChat, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "append message", store.NewSQL(database).Transcript.AppendMessages(t.Context(), releaseChat,
		wire.Message{ID: "earlier", Role: wire.MessageRoleTool, Content: "token=" + releaseValue}))
	testutil.FailErr(t, "close store", database.Close())
	return cfg
}

// heldSweep keeps a sweep of the chat inside its screening until the sweep's context ends.
type heldSweep struct {
	entered chan struct{}
	ended   atomic.Bool
}

func holdSweeps(matcher *secretmatch.Matcher) *heldSweep {
	held := &heldSweep{entered: make(chan struct{}, 1)}
	matcher.SetHarvestSource(func(ctx context.Context) []secretmatch.HarvestedValue {
		if secretmatch.AskAttributionFrom(ctx).SessionID != releaseChat {
			return nil
		}
		select {
		case held.entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		held.ended.Store(true)
		return nil
	})
	return held
}

func learnValue(matcher *secretmatch.Matcher) {
	matcher.Remember(releaseChat, []secretmatch.Remembered{{Secret: releaseValue, Name: "token"}})
}

// requireStoreReleased checks what the next start depends on: the lock is free and the store
// carries its clean marker.
func requireStoreReleased(t *testing.T, path string) {
	t.Helper()
	claim, err := hostlock.AcquireStore(path)
	testutil.FailErr(t, "claim the released store", err)
	defer claim.Release()
	database, err := db.Open(path)
	testutil.FailErr(t, "reopen store", err)
	defer func() { testutil.FailErr(t, "close reopened store", database.Close()) }()
	if database.IntegrityAuditDue() {
		t.Fatal("the store closed without its clean marker")
	}
}

func TestQuitReleasesEverythingWhileWorkIsHeld(t *testing.T) {
	const stuckRead = "read that cannot be cancelled"
	storeManagedSecret := func(t *testing.T, app *ServeApp) {
		body := `{"name":"release token","purpose":"release test","secret_value":"` + releaseValue +
			`","operation_id":"00000000-0000-4000-8000-0000000000d1"}`
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			"/v1/projects/"+testdbseed.DefaultProjectID+"/secrets", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		app.Server.ServeHTTP(response, req)
		if response.Code != http.StatusCreated {
			t.Fatalf("store managed secret = %d: %s", response.Code, response.Body.String())
		}
	}
	for name, start := range map[string]func(*testing.T, *ServeApp, *secretmatch.Matcher) (ended func() bool){
		"sweep the next start repeats": func(t *testing.T, app *ServeApp, matcher *secretmatch.Matcher) func() bool {
			held := holdSweeps(matcher)
			storeManagedSecret(t, app)
			testutil.Receive(t, "the sweep screens the message", held.entered)
			return held.ended.Load
		},
		"sweep for a learned value": func(t *testing.T, _ *ServeApp, matcher *secretmatch.Matcher) func() bool {
			held := holdSweeps(matcher)
			learnValue(matcher)
			testutil.Receive(t, "the sweep screens the message", held.entered)
			return held.ended.Load
		},
		stuckRead: func(t *testing.T, app *ServeApp, _ *secretmatch.Matcher) func() bool {
			repository := t.TempDir()
			pipe := filepath.Join(repository, ".git", "commondir")
			testutil.FailErr(t, "create git directory", os.Mkdir(filepath.Dir(pipe), 0o700))
			testutil.FailErr(t, "create pipe", unix.Mkfifo(pipe, 0o600))
			app.Server.Admin.Git.Worktrees.ScheduleRefresh(t.Context(), worktrees.RepoSpec{
				ProjectID: testdbseed.DefaultProjectID, RepoID: git.DeriveRepoID(repository), Toplevel: repository,
			})
			// Opening waits for the reader, which then waits for a line that never comes.
			writer, err := os.OpenFile(pipe, os.O_WRONLY, 0)
			testutil.FailErr(t, "open pipe", err)
			t.Cleanup(func() { _ = writer.Close() })
			return func() bool { return true }
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := releaseConfig(t)
			app, err := Build(t.Context(), cfg)
			testutil.FailErr(t, "build", err)
			t.Cleanup(func() { _ = app.Close() })
			ended := start(t, app, cfg.TestSecretMatcher)

			names := app.resources.lifecycle.Tracked(resourcelifecycle.DeviceScope())
			var open []string
			if name == stuckRead {
				open = staysOpen(names, []string{"worktree-inventory-join"})
			}
			if err := app.Close(); (err != nil) != (len(open) != 0) {
				t.Errorf("close = %v, want an error only for %v", err, open)
			}
			if !ended() {
				t.Error("the sweep was still running after the close")
			}
			if left := app.resources.lifecycle.Tracked(resourcelifecycle.DeviceScope()); !slices.Equal(left, open) {
				t.Errorf("resources left unreleased: %v, want %v", left, open)
			}
			requireStoreReleased(t, cfg.DBPath)
		})
	}
}

// buildWithServers builds an app that also tracks the runners and servers a started one has.
func buildWithServers(t *testing.T, cfg configuration.Config) *ServeApp {
	t.Helper()
	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "build", err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "listen", err)
	t.Cleanup(func() { _ = listener.Close() })
	app.resources.Track(runnerWork, 4, app.joinRunners)
	app.resources.setHTTPServer(&http.Server{})
	app.resources.setProfileServer(&http.Server{}, listener)
	return app
}

// A resource that does not end holds back what names it as a user and nothing else. The resources
// come from the built app, so one added later is covered. Each release holds the half of them
// whose position has one bit set, or has it clear: every two resources differ in some bit, so each
// is released once while the other is held.
func TestAnOpenResourceHoldsBackOnlyWhatItUses(t *testing.T) {
	cfg := releaseConfig(t)
	first := buildWithServers(t, cfg)
	names := first.resources.lifecycle.Tracked(resourcelifecycle.DeviceScope())
	testutil.FailErr(t, "close", first.Close())
	for name, users := range resourceUsers {
		if !slices.Contains(names, name) {
			t.Errorf("resourceUsers lists %s, which the app does not track", name)
		}
		for _, user := range users {
			if user != resourcelifecycle.AnyResource && (!slices.Contains(names, user) || slices.Index(names, user) > slices.Index(names, name)) {
				t.Errorf("%s does not close before %s, which it uses", user, name)
			}
		}
	}
	for bit := range bits.Len(uint(len(names) - 1)) {
		for _, set := range []int{0, 1} {
			var held []string
			for position, name := range names {
				if position>>bit&1 == set {
					held = append(held, name)
				}
			}
			t.Run(fmt.Sprintf("bit %d is %d", bit, set), func(t *testing.T) { releaseWhileHeld(t, cfg, names, held) })
		}
	}
}

// The first resource uses up the release's time and still ends. The others close all the same, and
// the close reports nothing.
func TestALateResourceCostsNoOtherItsRelease(t *testing.T) {
	cfg := releaseConfig(t)
	releaseCtx, end := context.WithCancel(t.Context())
	defer end()
	cfg.TestReleaseHold = func(string) error { end(); return nil }
	app := buildWithServers(t, cfg)
	testutil.FailErr(t, "close", app.resources.Close(releaseCtx))
	if left := app.resources.lifecycle.Tracked(resourcelifecycle.DeviceScope()); len(left) != 0 {
		t.Errorf("left open: %v", left)
	}
	requireStoreReleased(t, cfg.DBPath)
	testutil.FailErr(t, "close again", app.Close())
}

// staysOpen returns the names that a release leaves open while held do not end.
func staysOpen(names, held []string) []string {
	var open []string
	for _, name := range names {
		users := resourceUsers[name]
		if slices.Contains(held, name) || slices.ContainsFunc(open, func(user string) bool {
			return slices.Contains(users, user) || slices.Contains(users, resourcelifecycle.AnyResource)
		}) {
			open = append(open, name)
		}
	}
	return open
}

func releaseWhileHeld(t *testing.T, cfg configuration.Config, names, held []string) {
	releaseCtx, end := context.WithCancel(t.Context())
	defer end()
	holding := atomic.Bool{}
	holding.Store(true)
	cfg.TestReleaseHold = func(name string) error {
		if !holding.Load() || !slices.Contains(held, name) {
			return nil
		}
		end()
		return context.Canceled
	}
	app := buildWithServers(t, cfg)
	defer func() { _ = app.Close() }()

	want := staysOpen(names, held)
	if err := app.resources.Close(releaseCtx); err == nil {
		t.Error("the release hid the open resources")
	}
	if left := app.resources.lifecycle.Tracked(resourcelifecycle.DeviceScope()); !slices.Equal(left, want) {
		t.Errorf("left open %v\nwant %v", left, want)
	}
	if !slices.Contains(want, "instance-lock") {
		requireStoreReleased(t, cfg.DBPath)
	}

	holding.Store(false)
	testutil.FailErr(t, "close again once the resources end", app.Close())
	if left := app.resources.lifecycle.Tracked(resourcelifecycle.DeviceScope()); len(left) != 0 {
		t.Errorf("still open after the second close: %v", left)
	}
	requireStoreReleased(t, cfg.DBPath)
}

// send makes a request whose answer nobody reads.
func send(t *testing.T, url string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	testutil.FailErr(t, "build request", err)
	go func() {
		if response, err := http.DefaultClient.Do(request); err == nil {
			_ = response.Body.Close()
		}
	}()
}

func TestAServerEndsItsRequestsWhenTimeIsOver(t *testing.T) {
	entered := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-r.Context().Done()
	}))
	endServer := endOfServer(server.Config)
	server.Start()
	t.Cleanup(server.Close)
	send(t, server.URL)
	testutil.Receive(t, "the request is active", entered)
	over, end := context.WithCancel(t.Context())
	end()
	_ = endServer(over)
	testutil.FailErr(t, "end with time", endServer(t.Context()))
}

// A handler goes on after its connection has closed. Its server has not ended before the handler
// has, and what protects the handler stays.
func TestAServerStaysOpenWhileAHandlerRuns(t *testing.T) {
	cfg := releaseConfig(t)
	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "build", err)
	entered, finish := make(chan struct{}, 1), make(chan struct{})
	end := sync.OnceFunc(func() { close(finish) })
	t.Cleanup(func() { end(); _ = app.Close() })
	for _, track := range []func(*http.Server, net.Listener){
		func(server *http.Server, _ net.Listener) { app.resources.setHTTPServer(server) },
		app.resources.setProfileServer,
	} {
		server := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			entered <- struct{}{}
			<-finish
		})}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		testutil.FailErr(t, "listen", err)
		track(server, listener)
		go func() { _ = server.Serve(listener) }()
		send(t, "http://"+listener.Addr().String())
		testutil.Receive(t, "the handler runs", entered)
	}
	held := []string{"profile-server", "http-server"}
	want := staysOpen(app.resources.lifecycle.Tracked(resourcelifecycle.DeviceScope()), held)
	err = app.Close()
	for _, name := range held {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("close = %v, want it to name %s", err, name)
		}
	}
	if left := app.resources.lifecycle.Tracked(resourcelifecycle.DeviceScope()); !slices.Equal(left, want) {
		t.Errorf("left open %v\nwant %v", left, want)
	}
	end()
	testutil.FailErr(t, "close once the handlers end", app.Close())
	requireStoreReleased(t, cfg.DBPath)
}

// phaseHook runs once when a start enters its phase.
type phaseHook struct {
	at  startupprotocol.Phase
	run func() error
}

func (h *phaseHook) Phase(phase startupprotocol.Phase) error {
	if phase != h.at || h.run == nil {
		return nil
	}
	run := h.run
	h.run = nil
	return run()
}
func (*phaseHook) Ready(int) error     { return nil }
func (*phaseHook) Failed(string) error { return nil }

func TestAStartThatDoesNotFinishReleasesWhatItBuilt(t *testing.T) {
	failure := errors.New("the start failed")
	for name, end := range map[string]func(context.CancelFunc) error{
		"failed":      func(context.CancelFunc) error { return failure },
		"interrupted": func(interrupt context.CancelFunc) error { interrupt(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := releaseConfig(t)
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			var held *heldSweep
			cfg.Startup = &phaseHook{at: startupprotocol.PhaseServices, run: func() error {
				held = holdSweeps(cfg.TestSecretMatcher)
				learnValue(cfg.TestSecretMatcher)
				testutil.Receive(t, "the sweep screens the message", held.entered)
				return end(interrupt)
			}}
			if _, err := Build(ctx, cfg); !errors.Is(err, failure) && !errors.Is(err, context.Canceled) {
				t.Fatalf("build = %v, want the start's own end", err)
			}
			if held == nil || !held.ended.Load() {
				t.Error("the sweep was still running after the start had ended")
			}
			requireStoreReleased(t, cfg.DBPath)
		})
	}
}
