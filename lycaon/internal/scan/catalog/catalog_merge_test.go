package catalog_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

func userScanner(id, category string) scancatalog.ScannerEntry {
	return scancatalog.ScannerEntry{
		ID: id, Engine: id, ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{category},
		Command: []string{"true", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserSARIF,
	}
}

func TestCatalogStoreSerializesConcurrentDeviceCreates(t *testing.T) {
	root := configlayout.FindModuleRoot()
	home := t.TempDir()
	store := scancatalog.NewCatalogStore(root, home, nil)
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, entry := range []scancatalog.ScannerEntry{userScanner("custom-sca", "sca"), userScanner("custom-sast", "sast")} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- store.CreateUserExternalScanner(t.Context(), entry)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		testutil.FailErr(t, "concurrent create", err)
	}
	overlay, err := scancatalog.LoadUserScannerOverlay(scancatalog.UserScannersPath(home))
	testutil.FailErr(t, "load overlay", err)
	if len(overlay.Scanners) != 2 {
		t.Fatalf("concurrent creates persisted %d rows, want 2", len(overlay.Scanners))
	}
}

func TestCatalogStoreRollsBackWhenRegistryPublicationFails(t *testing.T) {
	root := configlayout.FindModuleRoot()
	home := t.TempDir()
	wantErr := errors.New("registry reload failed")
	var calls atomic.Int64
	store := scancatalog.NewCatalogStore(root, home, func() error {
		if calls.Add(1) == 1 {
			return wantErr
		}
		return nil
	})
	err := store.CreateUserExternalScanner(t.Context(), userScanner("custom-sca", "sca"))
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want publication failure", err)
	}
	overlay, loadErr := scancatalog.LoadUserScannerOverlay(scancatalog.UserScannersPath(home))
	testutil.FailErr(t, "load rolled back overlay", loadErr)
	if len(overlay.Scanners) != 0 || calls.Load() != 2 {
		t.Fatalf("rollback rows=%d publication_calls=%d", len(overlay.Scanners), calls.Load())
	}
}

// An enable-only project overlay loaded from YAML disables one stock scanner
// in the bundled catalog and leaves a valid merged catalog.
func TestMergeScannerCatalogProjectEnableOnly(t *testing.T) {
	project, err := scancatalog.LoadUserScannerOverlay(filepath.Join("testdata", "project-scanners.yaml"))
	testutil.FailErr(t, "LoadUserScannerOverlay", err)
	host, err := scancatalog.LoadScannerConfig()
	testutil.FailErr(t, "LoadScannerConfig", err)
	stock, ok := findScanner(host.Scanners, "lycaon-sca")
	if !ok || !stock.EnabledOrDefault() {
		t.Fatalf("bundled lycaon-sca = %+v, found %v; the fixture needs an enabled stock scanner", stock, ok)
	}
	entries, rejected, err := scancatalog.MergeScannerCatalog(host, nil, project, scancatalog.MergeOptions{})
	testutil.FailErr(t, "MergeScannerCatalog", err)
	if len(rejected) != 0 {
		t.Fatalf("rejected = %+v", rejected)
	}
	if len(entries) != len(host.Scanners) {
		t.Fatalf("merged %d entries, want the %d bundled", len(entries), len(host.Scanners))
	}
	merged, ok := findScanner(entries, "lycaon-sca")
	if !ok || merged.EnabledOrDefault() || merged.CatalogSource != scancatalog.CatalogSourceProject {
		t.Fatalf("merged lycaon-sca = %+v, found %v; want disabled from the project layer", merged, ok)
	}
	testutil.FailErr(t, "ValidateScannerConfig", scancatalog.ValidateScannerConfig(&scancatalog.ScannerConfig{Scanners: entries}))
}

func findScanner(entries []scancatalog.ScannerEntry, id string) (scancatalog.ScannerEntry, bool) {
	for _, e := range entries {
		if e.ID == id {
			return e, true
		}
	}
	return scancatalog.ScannerEntry{}, false
}

func TestMergeScannerCatalogProjectCommandRejected(t *testing.T) {
	host := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "lycaon-sca", Driver: scancatalog.DriverLibrary, Impl: "osv_scalibr", Engine: "osv-scalibr", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
	}}}
	project := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "lycaon-sca", Driver: scancatalog.DriverExternal, Categories: []string{"sca"},
		Command: []string{"echo", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserSARIF,
	}}}
	_, rejected, err := scancatalog.MergeScannerCatalog(host, nil, project, scancatalog.MergeOptions{})
	testutil.FailErr(t, "MergeScannerCatalog", err)
	if len(rejected) != 1 || rejected[0].Code != scancatalog.RejectProjectFieldsForbidden {
		t.Fatalf("want project_fields_forbidden, got %+v", rejected)
	}
}

func TestMergeScannerCatalogProjectUnknownID(t *testing.T) {
	host := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "lycaon-sca", Driver: scancatalog.DriverLibrary, Impl: "osv_scalibr", Engine: "osv-scalibr", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
	}}}
	disabled := false
	project := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "nope", Enabled: &disabled,
	}}}
	_, rejected, err := scancatalog.MergeScannerCatalog(host, nil, project, scancatalog.MergeOptions{})
	testutil.FailErr(t, "MergeScannerCatalog", err)
	if len(rejected) != 1 || rejected[0].Code != scancatalog.RejectProjectUnknownID {
		t.Fatalf("want project_unknown_id, got %+v", rejected)
	}
}

func TestMergeScannerCatalogUserNewLibraryRejected(t *testing.T) {
	host := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "lycaon-sca", Driver: scancatalog.DriverLibrary, Impl: "osv_scalibr", Engine: "osv-scalibr", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
	}}}
	user := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "evil-lib", Driver: scancatalog.DriverLibrary, Impl: "osv_scalibr", Categories: []string{"sca"},
	}}}
	_, rejected, err := scancatalog.MergeScannerCatalog(host, user, nil, scancatalog.MergeOptions{})
	testutil.FailErr(t, "MergeScannerCatalog", err)
	if len(rejected) != 1 || rejected[0].Code != scancatalog.RejectCommunityDriverForbidden {
		t.Fatalf("want community_driver_forbidden, got %+v", rejected)
	}
}

func TestMergeScannerCatalogUserExternalOK(t *testing.T) {
	host := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "lycaon-sca", Driver: scancatalog.DriverLibrary, Impl: "osv_scalibr", Engine: "osv-scalibr", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
	}}}
	user := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "semgrep", Driver: scancatalog.DriverExternal, Engine: "semgrep", ScopeKind: string(scancatalog.ScopeSourceDriver), Categories: []string{"sast"},
		Command: []string{"semgrep", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserSARIF,
	}}}
	entries, rejected, err := scancatalog.MergeScannerCatalog(host, user, nil, scancatalog.MergeOptions{})
	testutil.FailErr(t, "MergeScannerCatalog", err)
	if len(rejected) != 0 {
		t.Fatalf("rejected = %+v", rejected)
	}
	found := false
	for _, e := range entries {
		if e.ID == "semgrep" && e.CatalogSource == scancatalog.CatalogSourceUser {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing user external: %+v", entries)
	}
}

func TestMergeScannerCatalogRejectsUserClaimLast(t *testing.T) {
	host := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "lycaon-sca", Driver: scancatalog.DriverLibrary, Impl: "osv_scalibr", Engine: "osv-scalibr", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
	}}}
	for _, claimLast := range []bool{false, true} {
		user := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
			ID: "semgrep", Driver: scancatalog.DriverExternal, Engine: "semgrep", ScopeKind: string(scancatalog.ScopeSourceDriver), Categories: []string{"sast"},
			Command: []string{"semgrep", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserSARIF, ClaimLast: claimLast,
		}}}
		entries, rejected, err := scancatalog.MergeScannerCatalog(host, user, nil, scancatalog.MergeOptions{})
		testutil.FailErr(t, "MergeScannerCatalog", err)
		_, merged := findScanner(entries, "semgrep")
		if merged == claimLast || (len(rejected) == 1) != claimLast {
			t.Fatalf("claim_last=%v: merged=%v rejected=%+v", claimLast, merged, rejected)
		}
		if got := (&scancatalog.ScannerConfig{Scanners: entries}).ClaimLastScannerIDs(); len(got) != 0 {
			t.Fatalf("claim_last=%v: merged claim-last ids %v", claimLast, got)
		}
	}
}

func TestMergeScannerCatalogDisablesConflictingSlotOccupant(t *testing.T) {
	enabled := true
	host := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "stock", Driver: scancatalog.DriverLibrary, Impl: "stock", Engine: "stock", ScopeKind: string(scancatalog.ScopeSourceDriver), Categories: []string{"sast"}, Enabled: &enabled,
	}}}
	user := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "custom", Driver: scancatalog.DriverExternal, Engine: "custom", ScopeKind: string(scancatalog.ScopeSourceDriver), Categories: []string{"sast"},
		Command: []string{"custom", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserSARIF, Enabled: &enabled,
	}}}
	entries, rejected, err := scancatalog.MergeScannerCatalog(host, user, nil, scancatalog.MergeOptions{})
	testutil.FailErr(t, "MergeScannerCatalog", err)
	if len(rejected) != 1 || rejected[0].ID != "custom" || rejected[0].Code != scancatalog.RejectSlotConflict {
		t.Fatalf("rejected = %+v, want custom slot conflict", rejected)
	}
	selected := ""
	for _, entry := range entries {
		if entry.EnabledOrDefault() {
			if selected != "" {
				t.Fatalf("multiple enabled SAST scanners: %q and %q", selected, entry.ID)
			}
			selected = entry.ID
		}
	}
	if selected != "stock" {
		t.Fatalf("selected = %q, want deterministic first occupant", selected)
	}
}

func TestSetProjectScannerEnabledReplacesWholeSlotAtomically(t *testing.T) {
	root := configlayout.FindModuleRoot()
	home := t.TempDir()
	projectDir := t.TempDir()
	store := scancatalog.NewCatalogStore(root, home, nil)
	disabled := false
	err := store.CreateUserExternalScanner(t.Context(), scancatalog.ScannerEntry{
		ID: "custom-sca", Engine: "custom", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"}, Command: []string{"true", scancatalog.ArgTokenScanTarget},
		OutputParser: scanoutput.OutputParserSARIF, Enabled: &disabled,
	})
	testutil.FailErr(t, "CreateUserExternalScanner", err)
	testutil.FailErr(t, "SetProjectScannerEnabled",
		store.SetProjectScannerEnabled(t.Context(), projectDir, "custom-sca", true))

	cfg, err := scancatalog.LoadMergedScannerConfig(root, projectDir, home)
	testutil.FailErr(t, "LoadMergedScannerConfig", err)
	selected := ""
	for _, entry := range cfg.Scanners {
		if scancatalog.PrimaryCategory(entry.Categories) != "sca" || !entry.EnabledOrDefault() {
			continue
		}
		if selected != "" {
			t.Fatalf("SCA slot has both %q and %q enabled", selected, entry.ID)
		}
		selected = entry.ID
	}
	if selected != "custom-sca" {
		t.Fatalf("selected SCA scanner = %q, want custom-sca", selected)
	}
	overlay, err := scancatalog.LoadUserScannerOverlay(scancatalog.ProjectScannersPath(projectDir))
	testutil.FailErr(t, "LoadUserScannerOverlay", err)
	states := make(map[string]bool, len(overlay.Scanners))
	for _, row := range overlay.Scanners {
		states[row.ID] = row.EnabledOrDefault()
	}
	if !states["custom-sca"] || states["lycaon-sca"] {
		t.Fatalf("project slot rows = %+v, want custom true and stock false", states)
	}
}

func TestClearProjectScannerOverridesRemovesOverlayAndRestoresDeviceSettings(t *testing.T) {
	root := configlayout.FindModuleRoot()
	home := t.TempDir()
	projectDir := t.TempDir()
	store := scancatalog.NewCatalogStore(root, home, nil)

	deviceCfg, err := scancatalog.LoadMergedScannerConfig(root, "", home)
	testutil.FailErr(t, "LoadMergedScannerConfig device", err)
	var enabledID string
	for _, entry := range deviceCfg.Scanners {
		if entry.EnabledOrDefault() {
			enabledID = entry.ID
			break
		}
	}
	if enabledID == "" {
		t.Fatal("expected at least one device-enabled scanner")
	}

	testutil.FailErr(t, "SetProjectScannerEnabled false",
		store.SetProjectScannerEnabled(t.Context(), projectDir, enabledID, false))
	overlayPath := scancatalog.ProjectScannersPath(projectDir)
	if _, err := os.Stat(overlayPath); err != nil {
		t.Fatalf("expected project scanners.yaml before clear: %v", err)
	}

	testutil.FailErr(t, "ClearProjectScannerOverrides",
		store.ClearProjectScannerOverrides(t.Context(), projectDir))
	if _, err := os.Stat(overlayPath); !os.IsNotExist(err) {
		t.Fatalf("project scanners.yaml still exists after clear: err=%v", err)
	}

	afterCfg, err := scancatalog.LoadMergedScannerConfig(root, projectDir, home)
	testutil.FailErr(t, "LoadMergedScannerConfig after clear", err)
	for _, entry := range afterCfg.Scanners {
		if entry.CatalogSource == scancatalog.CatalogSourceProject {
			t.Fatalf("scanner %q still has project catalog source after clear", entry.ID)
		}
		if entry.ID == enabledID && !entry.EnabledOrDefault() {
			t.Fatalf("scanner %q remained disabled after clear", enabledID)
		}
	}

	// Clearing again when no project overlay exists succeeds cleanly.
	testutil.FailErr(t, "ClearProjectScannerOverrides idempotent",
		store.ClearProjectScannerOverrides(t.Context(), projectDir))
}

func TestSaveDeviceScannerEntryReplacesWholeSlotAtomically(t *testing.T) {
	root := configlayout.FindModuleRoot()
	home := t.TempDir()
	store := scancatalog.NewCatalogStore(root, home, nil)
	enabled := true
	entry := scancatalog.ScannerEntry{
		ID: "custom-sca", Driver: scancatalog.DriverExternal, Engine: "custom", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
		Command: []string{"true", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserSARIF, Enabled: &enabled,
	}
	testutil.FailErr(t, "SaveDeviceScannerEntry", store.SaveDeviceScannerEntry(t.Context(), entry))

	cfg, err := scancatalog.LoadMergedScannerConfig(root, "", home)
	testutil.FailErr(t, "LoadMergedScannerConfig", err)
	selected := ""
	for _, candidate := range cfg.Scanners {
		if scancatalog.PrimaryCategory(candidate.Categories) != "sca" || !candidate.EnabledOrDefault() {
			continue
		}
		if selected != "" {
			t.Fatalf("SCA slot has both %q and %q enabled", selected, candidate.ID)
		}
		selected = candidate.ID
	}
	if selected != "custom-sca" {
		t.Fatalf("selected SCA scanner = %q, want custom-sca", selected)
	}
}

func TestCreateUserExternalScannerAlwaysStartsDisabled(t *testing.T) {
	root := configlayout.FindModuleRoot()
	home := t.TempDir()
	store := scancatalog.NewCatalogStore(root, home, nil)
	enabled := true
	err := store.CreateUserExternalScanner(t.Context(), scancatalog.ScannerEntry{
		ID: "custom-sca", Engine: "custom", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"}, Command: []string{"true", scancatalog.ArgTokenScanTarget},
		OutputParser: scanoutput.OutputParserSARIF, Enabled: &enabled,
	})
	testutil.FailErr(t, "CreateUserExternalScanner", err)

	cfg, err := scancatalog.LoadMergedScannerConfig(root, "", home)
	testutil.FailErr(t, "LoadMergedScannerConfig", err)
	found := false
	for _, candidate := range cfg.Scanners {
		if candidate.ID != "custom-sca" {
			continue
		}
		found = true
		if candidate.Enabled == nil || *candidate.Enabled || candidate.EnabledOrDefault() {
			t.Fatalf("new user scanner bypassed slot selection: enabled=%v", candidate.Enabled)
		}
	}
	if !found {
		t.Fatal("created user scanner custom-sca missing from merged scanner config")
	}
}

func TestMergeScannerCatalogUserStockParserForbidden(t *testing.T) {
	host := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "lycaon-sca", Driver: scancatalog.DriverLibrary, Impl: "osv_scalibr", Engine: "osv-scalibr", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
	}}}
	// User rows reject the bundled parser.
	deny := []string{
		scanoutput.OutputParserOpengrepJSON,
	}
	for _, parser := range deny {
		user := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
			ID: "mytool", Driver: scancatalog.DriverExternal, Engine: "mytool", ScopeKind: string(scancatalog.ScopeSourceDriver), Categories: []string{"sast"},
			Command: []string{"mytool", scancatalog.ArgTokenScanTarget}, OutputParser: parser,
		}}}
		_, rejected, err := scancatalog.MergeScannerCatalog(host, user, nil, scancatalog.MergeOptions{})
		testutil.FailErr(t, "MergeScannerCatalog", err)
		if len(rejected) != 1 || rejected[0].Code != scancatalog.RejectCommunityParserForbidden {
			t.Fatalf("parser %q: want community_parser_forbidden, got %+v", parser, rejected)
		}
	}
}

func TestMergeScannerCatalogUserFindingsJSONAllowed(t *testing.T) {
	host := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "lycaon-sca", Driver: scancatalog.DriverLibrary, Impl: "osv_scalibr", Engine: "osv-scalibr", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
	}}}
	user := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "mytool", Driver: scancatalog.DriverExternal, Engine: "mytool", ScopeKind: string(scancatalog.ScopeSourceDriver), Categories: []string{"sast"},
		Command: []string{"mytool", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserFindingsJSON,
	}}}
	entries, rejected, err := scancatalog.MergeScannerCatalog(host, user, nil, scancatalog.MergeOptions{})
	testutil.FailErr(t, "MergeScannerCatalog", err)
	if len(rejected) != 0 {
		t.Fatalf("rejected = %+v", rejected)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
}

func TestMergeScannerCatalogMapJSONMapperMissing(t *testing.T) {
	host := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "lycaon-sca", Driver: scancatalog.DriverLibrary, Impl: "osv_scalibr", Engine: "osv-scalibr", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
	}}}
	user := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{
		{
			ID: "no-mapper-id", Driver: scancatalog.DriverExternal, Engine: "mytool", ScopeKind: string(scancatalog.ScopeSourceDriver), Categories: []string{"sast"},
			Command: []string{"mytool", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserMapJSON,
		},
		{
			ID: "mapper-file-absent", Driver: scancatalog.DriverExternal, Engine: "mytool", ScopeKind: string(scancatalog.ScopeSourceDriver), Categories: []string{"sast"},
			Command: []string{"mytool", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserMapJSON, MapperID: "ghost",
		},
	}}
	_, rejected, err := scancatalog.MergeScannerCatalog(host, user, nil, scancatalog.MergeOptions{UserConfigDir: t.TempDir()})
	testutil.FailErr(t, "MergeScannerCatalog", err)
	if len(rejected) != 2 {
		t.Fatalf("rejected = %+v", rejected)
	}
	for _, r := range rejected {
		if r.Code != scancatalog.RejectMapperMissing {
			t.Fatalf("want mapper_missing, got %+v", r)
		}
	}
}

func TestMergeScannerCatalogMapJSONMapperPresent(t *testing.T) {
	configDir := t.TempDir()
	mapperDir := filepath.Join(configDir, "scanners", "mappers")
	if err := os.MkdirAll(mapperDir, 0o755); err != nil {
		testutil.FailErr(t, "mkdir mappers", err)
	}
	body := "id: mytool_lite\nstdout_format: json\nitems_path: /results\nfields:\n  rule_id: /check_id\n  level: /severity\n"
	if err := os.WriteFile(filepath.Join(mapperDir, "mytool_lite.yaml"), []byte(body), 0o644); err != nil {
		testutil.FailErr(t, "write mapper", err)
	}
	host := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "lycaon-sca", Driver: scancatalog.DriverLibrary, Impl: "osv_scalibr", Engine: "osv-scalibr", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
	}}}
	user := &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{{
		ID: "mytool", Driver: scancatalog.DriverExternal, Engine: "mytool", ScopeKind: string(scancatalog.ScopeSourceDriver), Categories: []string{"sast"},
		Command: []string{"mytool", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserMapJSON, MapperID: "mytool_lite",
	}}}
	entries, rejected, err := scancatalog.MergeScannerCatalog(host, user, nil, scancatalog.MergeOptions{UserConfigDir: configDir})
	testutil.FailErr(t, "MergeScannerCatalog", err)
	if len(rejected) != 0 {
		t.Fatalf("rejected = %+v", rejected)
	}
	found := false
	for _, e := range entries {
		if e.ID == "mytool" && e.MapperID == "mytool_lite" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing map/json user row: %+v", entries)
	}
}

func TestLoadMergedScannerConfigRejectsProjectCommand(t *testing.T) {
	root := configlayout.FindModuleRoot()
	projectDir := t.TempDir()
	lycaonDir := filepath.Join(projectDir, settingsoverlay.DirName())
	if err := os.MkdirAll(lycaonDir, 0o755); err != nil {
		testutil.FailErr(t, "mkdir", err)
	}
	// Project overlays are enable-only: valid disable retains the scanner disabled,
	// while a row with forbidden fields (e.g. command) is reported as rejected.
	body := "scanners:\n  - id: lycaon-sca\n    enabled: false\n  - id: lycaon-sast\n    enabled: true\n    command: [\"evil\", \"--run\"]\n"
	if err := os.WriteFile(filepath.Join(lycaonDir, "scanners.yaml"), []byte(body), 0o644); err != nil {
		testutil.FailErr(t, "write", err)
	}
	cfg, rejected, err := scancatalog.LoadMergedScannerCatalog(root, projectDir, t.TempDir())
	testutil.FailErr(t, "LoadMergedScannerCatalog", err)
	foundDisabled := false
	for _, s := range cfg.Scanners {
		if s.ID == "lycaon-sca" {
			foundDisabled = true
			if s.EnabledOrDefault() {
				t.Fatal("expected lycaon-sca disabled via project enable-only")
			}
		}
		if s.ID == "lycaon-sast" && len(s.Command) > 0 && s.Command[0] == "evil" {
			t.Fatalf("forbidden project command leaked into merged scanner: %+v", s)
		}
	}
	if !foundDisabled {
		t.Fatal("lycaon-sca was dropped instead of retained as disabled")
	}
	foundRejected := false
	for _, r := range rejected {
		if r.ID == "lycaon-sast" && r.Code == scancatalog.RejectProjectFieldsForbidden {
			foundRejected = true
		}
	}
	if !foundRejected {
		t.Fatalf("rejected = %+v, want lycaon-sast with %s", rejected, scancatalog.RejectProjectFieldsForbidden)
	}
}

// A person's entry copied from any release's catalog row follows the row, and
// one they changed in any part stays theirs.
func TestCopiedScannersFollowTheirCatalogRow(t *testing.T) {
	known, err := scancatalog.LoadScannerCatalog()
	testutil.FailErr(t, "load scanner catalog", err)
	configDir := t.TempDir()
	mapper := scanoutput.MapperPath(configDir, "own")
	testutil.FailErr(t, "create mapper directory", os.MkdirAll(filepath.Dir(mapper), 0o700))
	testutil.FailErr(t, "write mapper", os.WriteFile(mapper, []byte("id: own\nstdout_format: json\nitems_path: /results\nfields:\n  rule_id: /id\n  level: /level\n"), 0o600))
	runOf := func(entry scancatalog.ScannerEntry) scancatalog.ScannerRun {
		return scancatalog.ScannerRun{
			Command: entry.Command, OutputParser: entry.OutputParser,
			OkExitCodes: entry.OkExitCodes, FindingsExitCodes: entry.FindingsExitCodes, ErrorsOnStderr: entry.ErrorsOnStderr,
		}
	}
	merge := func(entry scancatalog.ScannerEntry) scancatalog.ScannerEntry {
		t.Helper()
		merged, rejected, err := scancatalog.MergeScannerCatalog(nil, &scancatalog.ScannerConfig{Scanners: []scancatalog.ScannerEntry{entry}}, nil,
			scancatalog.MergeOptions{Known: known, UserConfigDir: configDir})
		testutil.FailErr(t, "merge", err)
		if len(merged) != 1 {
			t.Fatalf("%s: rejected %+v", entry.ID, rejected)
		}
		return merged[0]
	}
	changes := map[string]func(*scancatalog.ScannerEntry){
		"command": func(e *scancatalog.ScannerEntry) { e.Command = append(slices.Clone(e.Command), "--own") },
		"parser":  func(e *scancatalog.ScannerEntry) { e.OutputParser = scanoutput.OutputParserFindingsJSON },
		"mapper": func(e *scancatalog.ScannerEntry) {
			e.OutputParser, e.MapperID = scanoutput.OutputParserMapJSON, "own"
		},
		"exit codes": func(e *scancatalog.ScannerEntry) { e.OkExitCodes, e.FindingsExitCodes = []int{0, 7}, nil },
	}
	for _, row := range known.Entries() {
		current, _ := known.ScannerEntryFor(row.ID)
		copies := []scancatalog.ScannerEntry{current}
		for _, former := range row.FormerRows {
			copied := current
			copied.Command, copied.OutputParser = former.Command, former.OutputParser
			copied.OkExitCodes, copied.FindingsExitCodes, copied.ErrorsOnStderr = former.OkExitCodes, former.FindingsExitCodes, former.ErrorsOnStderr
			copies = append(copies, copied)
		}
		for i, copied := range copies {
			if got := runOf(merge(copied)); !reflect.DeepEqual(got, runOf(current)) {
				t.Errorf("%s copy %d: got %+v, want the current row", row.ID, i, got)
			}
			for name, change := range changes {
				own := copied
				change(&own)
				if got := merge(own); !reflect.DeepEqual(runOf(got), runOf(own)) || got.MapperID != own.MapperID {
					t.Errorf("%s copy %d: the person's own %s became %+v", row.ID, i, name, runOf(got))
				}
			}
		}
	}
}
