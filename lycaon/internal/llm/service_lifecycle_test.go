package llm

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/modelfeed"
	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestServiceCloseWaitsForModelFeedRefresh(t *testing.T) {
	refreshCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(done)
		<-refreshCtx.Done()
		close(exited)
	}()

	service := &Service{
		modelFeedRefreshCancel: cancel,
		modelFeedRefreshDone:   done,
	}
	testutil.FailErr(t, "close service", service.Close(t.Context()))
	select {
	case <-exited:
	default:
		t.Fatal("model feed refresh still running")
	}
}

func TestCanceledServiceAllocationDoesNotCreateDeviceState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(configdir.EnvConfigDir, filepath.Join(home, "device"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	service, err := NewService(ctx, nil, nil, nil, UtilityCallsDefault)
	if service != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled allocation = %v, %v", service, err)
	}
	entries, err := os.ReadDir(home)
	testutil.FailErr(t, "read untouched device directory", err)
	if len(entries) != 0 {
		t.Fatalf("canceled allocation created device state: %v", entries)
	}
}

func TestCanceledAllocationDrainsInitialProviderDiscovery(t *testing.T) {
	for _, kind := range []string{"registry", "service"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv(configdir.EnvConfigDir, t.TempDir())
			started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/tags" {
					http.NotFound(w, r)
					return
				}
				close(started)
				select {
				case <-r.Context().Done():
					close(canceled)
				case <-release:
				}
			}))
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })
			yaml := "providers:\n  - id: ollama\n    kind: ollama\n    base_url: " + server.URL + "/v1\n    api_key_env: \"\"\n    models: []\n" + MinimalShipHTTPRetryYAML
			stageShipProviders(t, yaml)
			local, err := userProvidersLocalPath()
			testutil.FailErr(t, "provider path", err)
			writeProvidersLocal(t, local, []byte(yaml))
			catalog, err := NewProviderCatalog()
			testutil.FailErr(t, "provider catalog", err)
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			type result struct {
				allocated bool
				err       error
			}
			done := make(chan result, 1)
			go func() {
				if kind == "service" {
					service, err := NewService(ctx, nil, nil, nil, UtilityCallsDefault)
					done <- result{service != nil, err}
					return
				}
				registry, err := NewRegistry(ctx, catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
				if err == nil {
					registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
				}
				done <- result{registry != nil, err}
			}()
			select {
			case <-started:
			case <-t.Context().Done():
				t.Fatal("initial discovery did not reach the provider")
			}
			cancel()
			select {
			case got := <-done:
				if got.allocated || !errors.Is(got.err, context.Canceled) {
					t.Fatalf("canceled allocation = %+v", got)
				}
			case <-t.Context().Done():
				t.Fatal("constructor did not join canceled discovery")
			}
			select {
			case <-canceled:
			case <-t.Context().Done():
				t.Fatal("constructor left its provider request running")
			}
		})
	}
}

func TestServiceCloseReportsCanceledJoinAndCanFinishAfterRefreshExits(t *testing.T) {
	done := make(chan struct{})
	canceled := false
	service := &Service{
		modelFeedRefreshCancel: func() { canceled = true },
		modelFeedRefreshDone:   done,
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := service.Close(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("unfinished refresh join error=%v, want cancellation", err)
	}
	if !canceled {
		t.Fatal("close did not request refresh cancellation before refusing the join")
	}
	select {
	case <-done:
		t.Fatal("canceled join invented refresh completion")
	default:
	}
	close(done)
	testutil.FailErr(t, "finish service shutdown after refresh exits", service.Close(t.Context()))
}

func TestGenerationStoreFailureKeepsExternalProviderAccessible(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"fixture-model"}]}`))
	}))
	t.Cleanup(server.Close)
	yaml := "providers:\n  - id: external\n    kind: ollama\n    base_url: " + server.URL + "/v1\n    models: []\n" + MinimalShipHTTPRetryYAML
	stageShipProviders(t, yaml)
	path, err := userProvidersLocalPath()
	testutil.FailErr(t, "find saved providers", err)
	writeProvidersLocal(t, path, []byte(yaml))
	dir := t.TempDir()
	testutil.FailErr(t, "damage selection journal", os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte("invalid journal\n"), 0600))
	store := modelstore.New(dir, nil)
	local := nativegen.Availability{Store: store, Runtime: nativegen.NewRuntime(nativegen.RuntimeConfig{ModelStore: store})}
	t.Cleanup(func() { testutil.FailErr(t, "close runtime", local.Runtime.Close()) })
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
	svc := startServiceWithFeed(t, &local, UtilityCallsDefault, true)
	if status := svc.Registry.LocalGenerationStatus(); status.State != "unavailable" || status.Detail == "" {
		t.Fatalf("local status: %+v", status)
	}
	provider, err := svc.Registry.Get("external")
	testutil.FailErr(t, "resolve external provider", err)
	if provider.ID() != "external" {
		t.Fatalf("resolved provider %q", provider.ID())
	}
	for _, entry := range svc.Registry.List(t.Context()) {
		if entry.ID == "external" && entry.Configured {
			return
		}
	}
	t.Fatal("configured external provider missing from Settings")
}

func TestServiceCloseReleasesIdleDiscoverySocket(t *testing.T) {
	closed := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "[]")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	client := fixtureDiscoveryClient(t)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	testutil.FailErr(t, "create discovery request", err)
	response, err := client.Do(request)
	testutil.FailErr(t, "open discovery socket", err)
	_, err = io.Copy(io.Discard, response.Body)
	testutil.FailErr(t, "drain response", err)
	testutil.FailErr(t, "release response body", response.Body.Close())
	registry := &Registry{}
	registry.discoveryClient = client
	svc := &Service{Registry: registry}
	testutil.FailErr(t, "close service", svc.Close(t.Context()))
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("discovery peer still connected after service closed")
	}
}

func TestNewServiceUsesSuppliedModelFeed(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
	startServiceWithFeed(t, nil, UtilityCallsDefault, true)
}

func startServiceWithFeed(t *testing.T, local *nativegen.Availability, policy UtilityCallsPolicy, wantRefresh bool) *Service {
	t.Helper()
	refreshed := make(chan string, 1)
	feed, err := modelfeed.New(modelfeed.Options{
		CacheDir: t.TempDir(),
		GetBytes: func(_ context.Context, rawURL string) ([]byte, error) {
			select {
			case refreshed <- rawURL:
			default:
			}
			return []byte(`{}`), nil
		},
	})
	testutil.FailErr(t, "create fixture feed", err)
	svc, err := NewService(t.Context(), nil, local, feed, policy)
	testutil.FailErr(t, "create service with fixture feed", err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		testutil.FailErr(t, "close service", svc.Close(ctx))
		if !wantRefresh {
			select {
			case <-refreshed:
				t.Error("service fetched a disabled model feed")
			default:
			}
		}
	})
	if got := svc.Registry.ModelFeed(); got != feed {
		t.Fatalf("registry model feed = %p, want supplied %p", got, feed)
	}
	if wantRefresh {
		select {
		case <-refreshed:
		case <-time.After(2 * time.Second):
			t.Fatal("startup refresh did not use supplied model feed")
		}
	}
	return svc
}

func TestServiceCloseReturnsContextErrorWhenCacheRefreshDoesNotFinish(t *testing.T) {
	feedCanceled := false
	feedDone := make(chan struct{})
	close(feedDone)

	// cacheRefreshDone is intentionally never closed to simulate a stuck refresh loop.
	stuckRefreshDone := make(chan struct{})
	svc := &Service{
		CacheRefresh:           cacherefresh.NewManager(nil, cacherefresh.Hooks{}),
		cacheRefreshDone:       stuckRefreshDone,
		modelFeedRefreshCancel: func() { feedCanceled = true },
		modelFeedRefreshDone:   feedDone,
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := svc.Close(ctx)
	if !feedCanceled {
		t.Fatal("Close must still stop model feed refresh even when cache refresh times out")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Close error = %v, want context.Canceled when cache refresh did not finish", err)
	}
}
