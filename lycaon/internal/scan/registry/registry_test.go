package registry

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogruntime"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/scan/drivers/libraryworker"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordingScanner struct {
	id         string
	categories []api.ScanCategory
	calls      int
}

func (s *recordingScanner) ID() string                     { return s.id }
func (s *recordingScanner) Categories() []api.ScanCategory { return s.categories }
func (s *recordingScanner) Check() error                   { return nil }
func (s *recordingScanner) Run(_ context.Context, _ scan.ScanRequest) (*scanoutput.Result, error) {
	s.calls++
	return &scanoutput.Result{Categories: s.categories}, nil
}

func TestRunBestSelectsScalibrForSCA(t *testing.T) {
	root := configlayout.FindModuleRoot()
	reg, err := New(t.Context(), Options{ModuleRoot: root, HomeDir: t.TempDir()})
	testutil.FailErr(t, "registry.New failed", err)
	candidates := reg.List(api.ScanCategorySCA)
	if len(candidates) == 0 || candidates[0].ID != "lycaon-sca" {
		t.Fatalf("sca candidates = %+v, want lycaon-sca first", candidates)
	}
	scaRec := &recordingScanner{id: "lycaon-sca", categories: []api.ScanCategory{api.ScanCategorySCA}}
	sastRec := &recordingScanner{id: "lycaon-sast", categories: []api.ScanCategory{api.ScanCategorySAST}}
	reg.scanners = catalogruntime.NewRegistry[scan.CodeScanner]()
	testutil.FailErr(t, "register recording sca scanner", reg.Register(scaRec))
	testutil.FailErr(t, "register recording sast scanner", reg.Register(sastRec))
	_, err = reg.RunBest(t.Context(), []api.ScanCategory{api.ScanCategorySCA}, scan.ScanRequest{ProjectDir: t.TempDir()})
	testutil.FailErr(t, "RunBest(SCA)", err)
	if scaRec.calls != 1 || sastRec.calls != 0 {
		t.Fatalf("recording calls sca=%d sast=%d, want 1 and 0", scaRec.calls, sastRec.calls)
	}
}

func TestLibraryScannerUsesManagedWorker(t *testing.T) {
	reg, err := New(t.Context(), Options{ModuleRoot: configlayout.FindModuleRoot(), HomeDir: t.TempDir()})
	testutil.FailErr(t, "registry.New", err)
	scanner, err := reg.Get("lycaon-sca")
	testutil.FailErr(t, "get SCA scanner", err)
	if _, ok := scanner.(*libraryworker.Scanner); !ok {
		t.Fatalf("SCA scanner type = %T want managed library worker", scanner)
	}
}

func TestRunBestSelectsOpenGrepForSAST(t *testing.T) {
	root := configlayout.FindModuleRoot()
	reg, err := New(t.Context(), Options{ModuleRoot: root, HomeDir: t.TempDir()})
	testutil.FailErr(t, "registry.New failed", err)
	candidates := reg.List(api.ScanCategorySAST)
	found := false
	for _, c := range candidates {
		if c.ID == "lycaon-sast" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected lycaon-sast in sast list")
	}
	scaRec := &recordingScanner{id: "lycaon-sca", categories: []api.ScanCategory{api.ScanCategorySCA}}
	sastRec := &recordingScanner{id: "lycaon-sast", categories: []api.ScanCategory{api.ScanCategorySAST}}
	reg.scanners = catalogruntime.NewRegistry[scan.CodeScanner]()
	testutil.FailErr(t, "register recording sca scanner", reg.Register(scaRec))
	testutil.FailErr(t, "register recording sast scanner", reg.Register(sastRec))
	_, err = reg.RunBest(t.Context(), []api.ScanCategory{api.ScanCategorySAST}, scan.ScanRequest{ProjectDir: t.TempDir()})
	testutil.FailErr(t, "RunBest(SAST)", err)
	if sastRec.calls != 1 || scaRec.calls != 0 {
		t.Fatalf("recording calls sast=%d sca=%d, want 1 and 0", sastRec.calls, scaRec.calls)
	}
}

func TestRunBestRequiresProjectDir(t *testing.T) {
	root := configlayout.FindModuleRoot()
	reg, err := New(t.Context(), Options{ModuleRoot: root, HomeDir: t.TempDir()})
	testutil.FailErr(t, "registry.New failed", err)
	_, err = reg.RunBest(context.Background(), []api.ScanCategory{api.ScanCategorySecret}, scan.ScanRequest{})
	if err == nil {
		t.Fatal("expected project dir error")
	}
}

func TestReloadMakesDeviceSlotReplacementImmediatelyRunnable(t *testing.T) {
	root := configlayout.FindModuleRoot()
	home := t.TempDir()
	reg, err := New(t.Context(), Options{ModuleRoot: root, HomeDir: home})
	testutil.FailErr(t, "registry.New", err)
	store := scancatalog.NewCatalogStore(root, home, nil)

	enabled := true
	err = store.SaveDeviceScannerEntry(t.Context(), scancatalog.ScannerEntry{
		ID: "custom-sca", Driver: scancatalog.DriverExternal, Engine: "true", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
		Command: []string{"true", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserSARIF, Enabled: &enabled,
	})
	testutil.FailErr(t, "SaveDeviceScannerEntry", err)
	testutil.FailErr(t, "Reload", reg.Reload())

	candidates := reg.List(api.ScanCategorySCA)
	if len(candidates) != 1 || candidates[0].ID != "custom-sca" {
		t.Fatalf("SCA selection = %+v, want custom-sca", candidates)
	}
	if _, err := reg.Get("custom-sca"); err != nil {
		t.Fatalf("custom-sca adapter missing after reload: %v", err)
	}
}

func TestListForProjectAppliesSlotOverrideWithoutChangingDeviceSelection(t *testing.T) {
	root := configlayout.FindModuleRoot()
	home := t.TempDir()
	projectDir := t.TempDir()
	store := scancatalog.NewCatalogStore(root, home, nil)
	disabled := false
	err := store.CreateUserExternalScanner(t.Context(), scancatalog.ScannerEntry{
		ID: "custom-sca", Engine: "true", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"}, Command: []string{"true", scancatalog.ArgTokenScanTarget},
		OutputParser: scanoutput.OutputParserSARIF, Enabled: &disabled,
	})
	testutil.FailErr(t, "CreateUserExternalScanner", err)
	err = store.SetProjectScannerEnabled(t.Context(), projectDir, "custom-sca", true)
	testutil.FailErr(t, "SetProjectScannerEnabled", err)

	reg, err := New(t.Context(), Options{
		ModuleRoot: root,
		HomeDir:    home,
		ProjectTierApplies: func(context.Context, string) bool {
			return true
		},
	})
	testutil.FailErr(t, "registry.New", err)

	device := reg.List(api.ScanCategorySCA)
	if len(device) != 1 || device[0].ID != "lycaon-sca" {
		t.Fatalf("device SCA selection = %+v, want lycaon-sca", device)
	}
	projectSelection := reg.ListForProject(t.Context(), projectDir, api.ScanCategorySCA)
	if len(projectSelection) != 1 || projectSelection[0].ID != "custom-sca" {
		t.Fatalf("project SCA selection = %+v, want custom-sca", projectSelection)
	}
}
