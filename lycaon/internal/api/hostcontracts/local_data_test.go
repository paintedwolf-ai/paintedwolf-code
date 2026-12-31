package hostcontracts

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/localdatatest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestLocalDataGetAndClear(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", base)

	fetchDir := filepath.Join(base, "fetch-cache")
	testutil.FailErr(t, "mkdir fetch", os.MkdirAll(fetchDir, 0o700))
	testutil.FailErr(t, "write fetch", os.WriteFile(filepath.Join(fetchDir, "a"), []byte("body"), 0o600))

	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{Store: storetest.New(t, testdbseed.DefaultProjectID)}, Storage: hostapi.StorageDependencies{DataDir: base}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)
	// Construct readers before installing opaque preservation canaries.
	protected := localdatatest.SeedProtected(t, base)

	req := httptest.NewRequest(http.MethodGet, "/v1/local-data", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthed GET status=%d", w.Code)
	}

	req = contractfixture.NewAuthedRequest(http.MethodGet, "/v1/local-data", nil)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", w.Code, w.Body.String())
	}
	var status wire.LocalDataStatus
	testutil.FailErr(t, "decode", json.NewDecoder(w.Body).Decode(&status))
	if len(status.Buckets) != len(localdata.Catalog()) {
		t.Fatalf("buckets=%d want %d", len(status.Buckets), len(localdata.Catalog()))
	}
	var fetchPresent bool
	var sawRebuildableTrue, sawRebuildableFalse bool
	for _, b := range status.Buckets {
		wantRebuildable := b.ID.IsRebuildable()
		if b.Rebuildable != wantRebuildable {
			t.Errorf("bucket %q rebuildable = %t, want %t", b.ID, b.Rebuildable, wantRebuildable)
		}
		if b.Rebuildable {
			sawRebuildableTrue = true
		} else {
			sawRebuildableFalse = true
		}
		if b.ID == wire.LocalDataBucketFetchCache {
			fetchPresent = b.Present
		}
	}
	if !sawRebuildableTrue || !sawRebuildableFalse {
		t.Fatalf("expected both rebuildable and non-rebuildable buckets in catalog (true=%t false=%t)", sawRebuildableTrue, sawRebuildableFalse)
	}
	if !fetchPresent {
		t.Fatal("fetch_cache should be present")
	}

	body, _ := json.Marshal(wire.LocalDataClearRequest{
		Buckets: []wire.LocalDataBucketId{wire.LocalDataBucketFetchCache},
	})
	req = contractfixture.NewAuthedRequest(http.MethodPost, "/v1/local-data/clear", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("clear status=%d body=%s", w.Code, w.Body.String())
	}
	var clearResp wire.LocalDataClearResponse
	testutil.FailErr(t, "decode clear", json.NewDecoder(w.Body).Decode(&clearResp))
	if len(clearResp.Results) != 1 || !clearResp.Results[0].OK {
		t.Fatalf("clear results: %+v", clearResp.Results)
	}

	entries, err := os.ReadDir(fetchDir)
	testutil.FailErr(t, "readdir fetch", err)
	if len(entries) != 0 {
		t.Fatalf("fetch-cache not cleared: %v", entries)
	}
	for _, p := range protected {
		data, err := os.ReadFile(p)
		testutil.FailErr(t, "durable", err)
		if string(data) != "keep\n" {
			t.Fatalf("durable wiped: %s", p)
		}
	}
}

func TestExtensionCacheClearReplacesDerivedCatalog(t *testing.T) {
	base := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", base)
	cache := filepath.Join(base, enginepaths.ExtensionsCacheDirName)
	testutil.FailErr(t, "mkdir extension cache", os.MkdirAll(cache, 0o700))
	testutil.FailErr(t, "write extension body", os.WriteFile(filepath.Join(cache, "body"), []byte("cached"), 0o600))

	deps := hostapi.Dependencies{Core: hostapi.CoreDependencies{Store: storetest.New(t, testdbseed.DefaultProjectID)}, Storage: hostapi.StorageDependencies{DataDir: base}}
	contractfixture.WithExtensionOwner(t)(&deps)
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, deps), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)
	desired := extpacks.EmptyDesired()
	unit := extpacks.GuidanceUnitID("coordinator-gate-blocked")
	desired.Disabled = []string{unit}
	previous, err := extpackstest.Resolve(t.Context(), desired, nil)
	testutil.FailErr(t, "resolve previous catalog", err)
	testutil.FailErr(t, "validate previous catalog", previous.BootError())
	if previous.HasLoaded(unit) {
		t.Fatal("previous catalog must exclude the disabled guidance")
	}
	extpacks.SetActive(previous)

	body, err := json.Marshal(wire.LocalDataClearRequest{
		Buckets: []wire.LocalDataBucketId{wire.LocalDataBucketExtensionCache},
	})
	testutil.FailErr(t, "marshal clear", err)
	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/local-data/clear", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("clear status=%d body=%s", w.Code, w.Body.String())
	}
	active := extpacks.Active()
	if active == nil || len(active.Desired.Disabled) != 0 || !active.HasLoaded(unit) {
		t.Fatalf("cache clear left stale active catalog: %+v", active)
	}
	entries, readErr := os.ReadDir(cache)
	testutil.FailErr(t, "read cleared cache", readErr)
	if len(entries) != 0 {
		t.Fatalf("extension cache not cleared: %v", entries)
	}
}

// Without an extension owner there is no derived catalog to replace, and the
// extension cache still clears as plain files.

func TestExtensionCacheClearsWithoutOwner(t *testing.T) {
	base := t.TempDir()
	cache := filepath.Join(base, enginepaths.ExtensionsCacheDirName)
	testutil.FailErr(t, "mkdir extension cache", os.MkdirAll(cache, 0o700))
	testutil.FailErr(t, "write extension body", os.WriteFile(filepath.Join(cache, "body"), []byte("cached"), 0o600))

	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{Store: storetest.New(t, testdbseed.DefaultProjectID)}, Storage: hostapi.StorageDependencies{DataDir: base}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)
	body, err := json.Marshal(wire.LocalDataClearRequest{Buckets: []wire.LocalDataBucketId{wire.LocalDataBucketId(localdata.BucketExtensionCache)}})
	testutil.FailErr(t, "encode clear request", err)
	response := httptest.NewRecorder()
	srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/local-data/clear", bytes.NewReader(body)))
	if response.Code != http.StatusOK {
		t.Fatalf("clear extension cache: status=%d body=%s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(filepath.Join(cache, "body")); !os.IsNotExist(err) {
		t.Fatalf("extension cache body survived the clear: %v", err)
	}
}

func TestLocalDataUnknownBucket400(t *testing.T) {
	base := t.TempDir()
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{Store: storetest.New(t, testdbseed.DefaultProjectID)}, Storage: hostapi.StorageDependencies{DataDir: base}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)

	body := []byte(`{"buckets":["not_a_real_bucket"]}`)
	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/local-data/clear", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400 body=%s", w.Code, w.Body.String())
	}
}

func TestLocalDataEmptyBuckets400(t *testing.T) {
	base := t.TempDir()
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{Store: storetest.New(t, testdbseed.DefaultProjectID)}, Storage: hostapi.StorageDependencies{DataDir: base}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)

	body := []byte(`{"buckets":[]}`)
	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/local-data/clear", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400 body=%s", w.Code, w.Body.String())
	}
}
