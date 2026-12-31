package registry_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/registry"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRegistryLoadsMissingBinaryPolicyFromDeviceCatalog(t *testing.T) {
	for _, skip := range []bool{true, false} {
		name := "required"
		if skip {
			name = "optional"
		}
		t.Run(name, func(t *testing.T) {
			root, home := configlayout.FindModuleRoot(), t.TempDir()
			enabled := true
			entry := scancatalog.ScannerEntry{
				ID: "missing", Driver: scancatalog.DriverExternal, Engine: "missing",
				ScopeKind: string(scancatalog.ScopeSourceDriver), Categories: []string{"sast", "security"},
				Command:      []string{"definitely-not-a-scanner-binary-xyz", scancatalog.ArgTokenScanTarget},
				OutputParser: scanoutput.OutputParserSARIF, Enabled: &enabled, SkipIfBinaryMissing: &skip,
			}
			catalog := scancatalog.NewCatalogStore(root, home, nil)
			testutil.FailErr(t, "save device scanner", catalog.SaveDeviceScannerEntry(t.Context(), entry))
			reg, err := registry.New(t.Context(), registry.Options{ModuleRoot: root, HomeDir: home})
			testutil.FailErr(t, "load registry", err)
			t.Cleanup(func() { testutil.FailErr(t, "close registry", reg.Close(context.WithoutCancel(t.Context()))) })
			if _, err := reg.Get(entry.ID); err == nil {
				t.Fatal("missing scanner was registered")
			}
			got, err := reg.List(api.ScanCategorySAST)
			testutil.FailErr(t, "list scanners", err)
			if len(got) != 0 {
				t.Fatalf("SAST selection = %+v, want missing scanner omitted", got)
			}
			available, err := reg.List(api.ScanCategorySCA)
			testutil.FailErr(t, "list remaining scanners", err)
			if len(available) == 0 {
				t.Fatal("missing user program disabled unrelated scanners")
			}
		})
	}
}
