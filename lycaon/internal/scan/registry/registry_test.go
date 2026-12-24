package registry_test

import (
	"context"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/scan/drivers/libraryworker"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/registry"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRunBestSelectsScalibrForSCA(t *testing.T) {
	root := configlayout.FindModuleRoot()
	reg, err := registry.New(t.Context(), registry.Options{ModuleRoot: root})
	testutil.FailErr(t, "registry.New failed", err)
	candidates, err := reg.List(api.ScanCategorySCA)
	testutil.FailErr(t, "list scanners", err)
	if len(candidates) == 0 {
		t.Fatal("expected sca scanner")
	}
	if candidates[0].ID != "lycaon-sca" {
		t.Fatalf("sca scanner = %q", candidates[0].ID)
	}
}

func TestLibraryScannerUsesManagedWorker(t *testing.T) {
	reg, err := registry.New(t.Context(), registry.Options{ModuleRoot: configlayout.FindModuleRoot()})
	testutil.FailErr(t, "registry.New", err)
	scanner, err := reg.Get("lycaon-sca")
	testutil.FailErr(t, "get SCA scanner", err)
	if _, ok := scanner.(*libraryworker.Scanner); !ok {
		t.Fatalf("SCA scanner type = %T want managed library worker", scanner)
	}
}

func TestRunBestSelectsOpenGrepForSAST(t *testing.T) {
	root := configlayout.FindModuleRoot()
	reg, err := registry.New(t.Context(), registry.Options{ModuleRoot: root})
	testutil.FailErr(t, "registry.New failed", err)
	candidates, err := reg.List(api.ScanCategorySAST)
	testutil.FailErr(t, "list scanners", err)
	found := false
	for _, c := range candidates {
		if c.ID == "lycaon-sast" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected lycaon-sast in sast list")
	}
}

func TestRunBestRequiresProjectDir(t *testing.T) {
	root := configlayout.FindModuleRoot()
	reg, err := registry.New(t.Context(), registry.Options{ModuleRoot: root})
	testutil.FailErr(t, "registry.New failed", err)
	_, err = reg.RunBest(context.Background(), []api.ScanCategory{api.ScanCategorySecret}, scan.ScanRequest{})
	if err == nil {
		t.Fatal("expected project dir error")
	}
}

func TestReloadMakesDeviceSlotReplacementImmediatelyRunnable(t *testing.T) {
	root := configlayout.FindModuleRoot()
	home := t.TempDir()
	reg, err := registry.New(t.Context(), registry.Options{ModuleRoot: root, HomeDir: home})
	testutil.FailErr(t, "registry.New", err)
	store := scancatalog.NewCatalogStore(root, home, nil)

	enabled := true
	err = store.SaveDeviceScannerEntry(t.Context(), scancatalog.ScannerEntry{
		ID: "custom-sca", Driver: scancatalog.DriverExternal, Engine: "true", ScopeKind: string(scancatalog.ScopeDependencies), Categories: []string{"sca"},
		Command: []string{"true", scancatalog.ArgTokenScanTarget}, OutputParser: scanoutput.OutputParserSARIF, Enabled: &enabled,
	})
	testutil.FailErr(t, "SaveDeviceScannerEntry", err)
	testutil.FailErr(t, "Reload", reg.Reload())

	candidates, err := reg.List(api.ScanCategorySCA)
	testutil.FailErr(t, "list scanners", err)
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

	reg, err := registry.New(t.Context(), registry.Options{
		ModuleRoot: root,
		HomeDir:    home,
		ProjectTierApplies: func(context.Context, string) bool {
			return true
		},
	})
	testutil.FailErr(t, "registry.New", err)

	device, err := reg.List(api.ScanCategorySCA)
	testutil.FailErr(t, "list scanners", err)
	if len(device) != 1 || device[0].ID != "lycaon-sca" {
		t.Fatalf("device SCA selection = %+v, want lycaon-sca", device)
	}
	projectSelection, err := reg.ListForProject(t.Context(), projectDir, api.ScanCategorySCA)
	testutil.FailErr(t, "ListForProject", err)
	if len(projectSelection) != 1 || projectSelection[0].ID != "custom-sca" {
		t.Fatalf("project SCA selection = %+v, want custom-sca", projectSelection)
	}

	// While the project's file can't be read, the device's scanner still runs, and
	// the error says that the project may select another.
	overlay := scancatalog.ProjectScannersPath(projectDir)
	saved, err := os.ReadFile(overlay)
	testutil.FailErr(t, "read project scanners", err)
	testutil.FailErr(t, "break project scanners", os.WriteFile(overlay, []byte("scanners:\n\t- id: custom-sca\n"), 0o600))
	projectSelection, err = reg.ListForProject(t.Context(), projectDir, api.ScanCategorySCA)
	if err == nil || len(projectSelection) != 1 || projectSelection[0].ID != "lycaon-sca" {
		t.Fatalf("selection with unreadable project scanners = %+v, %v; want lycaon-sca and an error", projectSelection, err)
	}
	testutil.FailErr(t, "restore project scanners", os.WriteFile(overlay, saved, 0o600))
	projectSelection, err = reg.ListForProject(t.Context(), projectDir, api.ScanCategorySCA)
	testutil.FailErr(t, "ListForProject after the repair", err)
	if len(projectSelection) != 1 || projectSelection[0].ID != "custom-sca" {
		t.Fatalf("project SCA selection after the repair = %+v, want custom-sca", projectSelection)
	}
}
