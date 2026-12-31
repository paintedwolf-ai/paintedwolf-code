package hostcontracts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestScanRootSelectionUsesAttachedIdentity(t *testing.T) {
	srv := contractfixture.NewTestServer(t)
	p := &project.Project{Roots: []project.Root{
		{ID: "primary", Path: "/workspace/primary", IsPrimary: true},
		{ID: "secondary", Path: "/workspace/secondary"},
	}}
	for _, all := range []bool{false, true} {
		for _, id := range []string{"", "primary", "secondary", "foreign", "/workspace/secondary"} {
			t.Run(id+"/"+map[bool]string{false: "one", true: "all"}[all], func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/?root_id="+url.QueryEscape(id), nil)
				w := httptest.NewRecorder()
				got, ok := srv.Admin.Scan.RequireScanRoots(w, req, p, all)
				if id == "foreign" || id == "/workspace/secondary" {
					if ok || w.Code != http.StatusNotFound {
						t.Fatalf("unattached identity accepted: %v, %d", got, w.Code)
					}
					return
				}
				want := []string{"/workspace/primary"}
				if id == "secondary" {
					want = []string{"/workspace/secondary"}
				} else if id == "" && all {
					want = append(want, "/workspace/secondary")
				}
				if !ok || !reflect.DeepEqual(got, want) {
					t.Fatalf("root selection = %v, %v; want %v", got, ok, want)
				}
			})
		}
	}
}

func TestEveryScanRootRouteRejectsForeignMembership(t *testing.T) {
	srv, proj := contractfixture.LedgerTestProject(t)
	base := "/v1/projects/" + proj.ID
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, base + "/scans?", ""},
		{http.MethodPost, base + "/scans?", `{}`},
		{http.MethodGet, base + "/security?", ""},
		{http.MethodPost, base + "/findings/query?", `{}`},
		{http.MethodGet, base + "/findings/ignores?", ""},
		{http.MethodPost, base + "/findings/ignores?", `{"path":"**","reason":"fixture"}`},
		{http.MethodDelete, base + "/findings/ignores/example?", ""},
		{http.MethodPost, base + "/findings/export?", `{"format":"sarif"}`},
	} {
		t.Run(route.method+route.path, func(t *testing.T) {
			w := contractfixture.LedgerRequest(t, srv, route.method, route.path+"root_id=foreign", route.body)
			if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `"root_not_found"`) {
				t.Fatalf("foreign scope status = %d, body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func TestSecondaryRootIgnoreDoesNotWritePrimaryRoot(t *testing.T) {
	srv, proj := contractfixture.LedgerTestProject(t)
	secondary := t.TempDir()
	change, err := srv.Sources.Workspace.ProjectRegistry.AttachRoot(t.Context(), proj.ID, project.AttachRootParams{Path: secondary})
	testutil.FailErr(t, "attach secondary root", err)
	base := "/v1/projects/" + proj.ID + "/findings/ignores"
	w := contractfixture.LedgerRequest(t, srv, http.MethodPost, base+"?root_id="+change.Added.ID,
		`{"path":"fixture/**","kind":"sast","reason":"secondary fixture"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("secondary ignore status = %d, body=%s", w.Code, w.Body.String())
	}
	var secondaryList wire.FindingIgnoreListResponse
	testutil.FailErr(t, "decode secondary catalog", json.Unmarshal(w.Body.Bytes(), &secondaryList))
	if secondaryList.Path != filepath.Join(change.Added.Path, ".paintedwolf", "ignores.yaml") {
		t.Fatalf("ignore written outside selected root: %s", secondaryList.Path)
	}
	w = contractfixture.LedgerRequest(t, srv, http.MethodGet, base, "")
	var primaryList wire.FindingIgnoreListResponse
	testutil.FailErr(t, "decode primary catalog", json.Unmarshal(w.Body.Bytes(), &primaryList))
	for _, rule := range primaryList.Rules {
		if rule.Withdrawable || rule.Path == "fixture/**" {
			t.Fatalf("secondary decision leaked into primary catalog: %+v", rule)
		}
	}
}

func TestFullScanDefaultCoversAllAttachedRootsAndExplicitScopesSecondary(t *testing.T) {
	newTwoRootServer := func(t *testing.T, dbName string) (*hostapi.Server, *scan.SQLStore, wire.Project, string, string, string) {
		t.Helper()
		primary := t.TempDir()
		secondary := t.TempDir()
		testutil.FailErr(t, "write primary file", os.WriteFile(filepath.Join(primary, "main.go"), []byte("package main\n"), 0o600))
		testutil.FailErr(t, "write secondary file", os.WriteFile(filepath.Join(secondary, "sec.go"), []byte("package sec\n"), 0o600))

		store := scan.NewSQLStore(testdbfixture.Open(t, dbName))
		coord := scantest.Coordinator(t, store, nil)
		registry := contractfixture.MultiScannerRegistry{}
		var attached []scan.RequiredRoot
		srv, _, _ := contractfixture.NewSettingsTestServer(t, func(d *hostapi.Dependencies) {
			gates := scancfg.DefaultGatesConfig()
			d.Scans.ScanCoordinator = coord
			d.Scans.ScannerRegistry = registry
			d.Scans.ScanCadence = scancadence.New(store, coord, registry, d.Core.Settings.SecurityScanners, gates, &scan.TriggerService{
				Coordinator: coord, Registry: registry, Gates: gates, Settings: d.Core.Settings.SecurityScanners,
			})
			d.Scans.ScanCadence.RootIdentity = func(_ context.Context, projectID, path string) (scan.RequiredRoot, bool, error) {
				i := slices.IndexFunc(attached, func(root scan.RequiredRoot) bool {
					return root.ProjectID == projectID && root.CanonicalPath == path
				})
				if i < 0 {
					return scan.RequiredRoot{}, false, nil
				}
				return attached[i], true, nil
			}
		})
		var proj wire.Project
		contractfixture.DecodeCreateProjectForTest(t, srv, primary, &proj)
		change, err := srv.Sources.Workspace.ProjectRegistry.AttachRoot(t.Context(), proj.ID, project.AttachRootParams{Path: secondary})
		testutil.FailErr(t, "attach secondary root", err)
		contractfixture.DrainBackground(t, srv)
		for _, root := range change.After.Roots {
			path, err := scan.CanonicalPath(root.Path)
			testutil.FailErr(t, "canonical root path", err)
			attached = append(attached, scan.RequiredRoot{RootID: root.ID, Incarnation: root.Incarnation(), ProjectID: proj.ID, CanonicalPath: path})
		}
		return srv, store, proj, contractfixture.PrimaryRootPath(proj), change.Added.Path, change.Added.ID
	}

	t.Run("default full pass includes every attached root", func(t *testing.T) {
		srv, store, proj, primaryPath, secondaryPath, _ := newTwoRootServer(t, "scan-full-default.db")
		w := contractfixture.LedgerRequest(t, srv, http.MethodPost, "/v1/projects/"+proj.ID+"/scans", `{}`)
		if w.Code != http.StatusAccepted {
			t.Fatalf("default full scan status = %d body = %s", w.Code, w.Body.String())
		}
		var resp wire.FullScanResponse
		testutil.FailErr(t, "decode full scan response", json.Unmarshal(w.Body.Bytes(), &resp))
		if len(resp.Passes) != 1 {
			t.Fatalf("passes = %d, want 1", len(resp.Passes))
		}
		pass, err := store.FullPasses.FullPass(t.Context(), resp.Passes[0].AssessmentID)
		testutil.FailErr(t, "load persisted full pass", err)
		if pass == nil {
			t.Fatal("persisted full pass not found")
		}
		covered := map[string]bool{}
		for _, r := range pass.RequiredRoots {
			covered[r.CanonicalPath] = true
		}
		for _, m := range pass.Members {
			covered[m.CanonicalPath] = true
		}
		if !covered[primaryPath] || !covered[secondaryPath] {
			t.Fatalf("default full pass roots = %v, want both %q and %q", covered, primaryPath, secondaryPath)
		}
	})

	t.Run("explicit root_id scopes full pass to secondary only", func(t *testing.T) {
		srv, store, proj, primaryPath, secondaryPath, secondaryID := newTwoRootServer(t, "scan-full-secondary.db")
		w := contractfixture.LedgerRequest(t, srv, http.MethodPost, "/v1/projects/"+proj.ID+"/scans?root_id="+secondaryID, `{}`)
		if w.Code != http.StatusAccepted {
			t.Fatalf("secondary full scan status = %d body = %s", w.Code, w.Body.String())
		}
		var resp wire.FullScanResponse
		testutil.FailErr(t, "decode secondary full scan response", json.Unmarshal(w.Body.Bytes(), &resp))
		if len(resp.Passes) != 1 {
			t.Fatalf("passes = %d, want 1", len(resp.Passes))
		}
		pass, err := store.FullPasses.FullPass(t.Context(), resp.Passes[0].AssessmentID)
		testutil.FailErr(t, "load persisted secondary full pass", err)
		if pass == nil {
			t.Fatal("persisted secondary full pass not found")
		}
		covered := map[string]bool{}
		for _, r := range pass.RequiredRoots {
			covered[r.CanonicalPath] = true
		}
		for _, m := range pass.Members {
			covered[m.CanonicalPath] = true
		}
		if !covered[secondaryPath] || covered[primaryPath] {
			t.Fatalf("secondary full pass roots = %v, want only %q", covered, secondaryPath)
		}
	})
}
