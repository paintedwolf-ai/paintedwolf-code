package registry_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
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

func TestSelectForProjectAppliesSlotOverrideWithoutChangingDeviceSelection(t *testing.T) {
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

	var scheduled []string
	var gateErr error
	reg, err := registry.New(t.Context(), registry.Options{
		ModuleRoot:        root,
		HomeDir:           home,
		ProjectApplies:    func(context.Context, string) (bool, error) { return gateErr == nil, gateErr },
		ScheduledScanners: func(context.Context, string) ([]string, error) { return scheduled, nil },
	})
	testutil.FailErr(t, "registry.New", err)

	device, err := reg.List(api.ScanCategorySCA)
	testutil.FailErr(t, "list scanners", err)
	if len(device) != 1 || device[0].ID != "lycaon-sca" {
		t.Fatalf("device SCA selection = %+v, want lycaon-sca", device)
	}
	projectSelection := readable(t, reg.SelectForProject(t.Context(), projectDir, api.ScanCategorySCA))
	if len(projectSelection) != 1 || projectSelection[0].ID != "custom-sca" {
		t.Fatalf("project SCA selection = %+v, want custom-sca", projectSelection)
	}

	// While the selection can't be read, the scanners in the schedule stay
	// selected; neither the device's selection nor an empty one stands for it.
	overlay := scancatalog.ProjectScannersPath(projectDir)
	saved, err := os.ReadFile(overlay)
	testutil.FailErr(t, "read project scanners", err)
	for name, fault := range map[string]struct {
		file []byte
		gate error
		want string
	}{
		"broken file":         {file: []byte("scanners:\n\t- id: custom-sca\n"), want: "scanners.yaml"},
		"unreadable projects": {file: saved, gate: errors.New("store is closed"), want: "store is closed"},
	} {
		for _, stored := range [][]string{nil, {"custom-sca"}} {
			testutil.FailErr(t, "write project scanners", os.WriteFile(overlay, fault.file, 0o600))
			scheduled, gateErr = stored, fault.gate
			detail := ""
			got := reg.SelectForProject(t.Context(), projectDir, api.ScanCategorySCA).Scanners(func(cause *scancatalog.UnreadSelectionError) { detail = cause.Error() })
			if !strings.Contains(detail, fault.want) {
				t.Errorf("%s: cause = %q, want %q", name, detail, fault.want)
			}
			if ids := scannerIDs(got); !slices.Equal(ids, stored) {
				t.Errorf("%s: selection = %v, want the stored %v", name, ids, stored)
			}
			if len(stored) == 0 {
				var unread *scancatalog.UnreadSelectionError
				if _, err := reg.RunBest(t.Context(), []api.ScanCategory{api.ScanCategorySCA}, scan.ScanRequest{ProjectDir: projectDir}); !errors.As(err, &unread) {
					t.Errorf("%s: RunBest err = %v, want UnreadSelectionError", name, err)
				}
			}
		}
	}

	testutil.FailErr(t, "restore project scanners", os.WriteFile(overlay, saved, 0o600))
	scheduled, gateErr = nil, nil
	projectSelection = readable(t, reg.SelectForProject(t.Context(), projectDir, api.ScanCategorySCA))
	if ids := scannerIDs(projectSelection); !slices.Equal(ids, []string{"custom-sca"}) {
		t.Fatalf("project SCA selection after the repair = %v, want custom-sca", ids)
	}
}

func readable(t *testing.T, selection scan.Selection) []scan.ScannerMeta {
	t.Helper()
	return selection.Scanners(func(cause *scancatalog.UnreadSelectionError) { t.Fatalf("selection is unreadable: %v", cause) })
}

func scannerIDs(scanners []scan.ScannerMeta) []string {
	var ids []string
	for _, scanner := range scanners {
		ids = append(ids, scanner.ID)
	}
	return ids
}

func TestUnreadDeviceSelectionPreservesScheduleUntilRepair(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	file := scancatalog.UserScannersPath(home)
	testutil.FailErr(t, "write unfinished selection", os.WriteFile(file, []byte("scanners: ["), 0o600))
	root := configlayout.FindModuleRoot()
	reg, err := registry.New(t.Context(), registry.Options{
		ModuleRoot: root, HomeDir: home,
		ScheduledScanners: func(context.Context, string) ([]string, error) {
			return []string{"lycaon-sca"}, nil
		},
	})
	testutil.FailErr(t, "start with unread selection", err)
	t.Cleanup(func() { testutil.FailErr(t, "close registry", reg.Close(context.WithoutCancel(t.Context()))) })
	selection := reg.SelectForProject(t.Context(), project)
	if selection.State("lycaon-sca") != scan.ScannerSelected || selection.State("lycaon-sast") != scan.SelectionNotKnown {
		t.Fatalf("unread selection changed scheduled scanners: %+v", selection)
	}
	testutil.FailErr(t, "remove unfinished file", os.Remove(file))
	store := scancatalog.NewCatalogStore(root, home, nil)
	testutil.FailErr(t, "write replacement", store.SaveDeviceScannerEntry(t.Context(), scancatalog.ScannerEntry{
		ID: "custom-sca", Driver: scancatalog.DriverExternal, Engine: "true", ScopeKind: string(scancatalog.ScopeDependencies),
		Categories: []string{"sca"}, Command: []string{"true", scancatalog.ArgTokenScanTarget},
		OutputParser: scanoutput.OutputParserSARIF, Enabled: new(true),
	}))
	got := readable(t, reg.SelectForProject(t.Context(), project, api.ScanCategorySCA))
	if len(got) != 1 || got[0].ID != "custom-sca" {
		t.Fatalf("selection after repair = %+v", got)
	}
	_, err = reg.Get("custom-sca")
	testutil.FailErr(t, "load replacement adapter", err)
}
