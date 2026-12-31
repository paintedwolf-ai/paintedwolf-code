package contract

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/scan/registry"
	"github.com/lycaon/lycaon/internal/scan/rules"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestScannerConfigContract(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	lycaonRoot := filepath.Join(root, "lycaon")
	cfg, err := scancatalog.LoadScannerConfig()
	contractcheck.FailErr(t, "scancatalog.LoadScannerConfig failed", err)
	if err := scancatalog.ValidateScannerConfig(cfg); err != nil {
		contractcheck.FailErr(t, "scancatalog.ValidateScannerConfig failed", err)
	}
	reg, err := registry.New(t.Context(), registry.Options{ModuleRoot: lycaonRoot})
	contractcheck.FailErr(t, "registry.New failed", err)
	scanners, err := reg.List()
	contractcheck.FailErr(t, "list scanners", err)
	if len(scanners) < 3 {
		t.Fatalf("expected >=3 enabled scanners, got %d", len(scanners))
	}
}

func TestGateRulePathsExist(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	lycaonRoot := filepath.Join(root, "lycaon")
	gates, err := rules.LoadOpengrepGates()
	contractcheck.FailErr(t, "rules.LoadOpengrepGates failed", err)
	paths, err := rules.MaterializeGateRules(gates, lycaonRoot, t.TempDir())
	contractcheck.FailErr(t, "rules.MaterializeGateRules failed", err)
	if len(paths) == 0 {
		t.Fatal("expected gate rule paths")
	}
}

var wantRulesProvenanceVendorIDs = []string{
	"patched-codes",
	"dgryski-go",
	"elttam",
	"0xdea",
	"dotta",
	"apiiro-malicious",
}

// Every vendored rule tree has a provenance entry and every provenance entry
// has its rule tree.
func TestRulesProvenanceVendorsSchema(t *testing.T) {
	t.Parallel()
	vendorRoot := filepath.Join(contractcheck.RepoRoot(t), "lycaon", "config", "runtime", "scanners", "rules", "vendor")
	entries, err := os.ReadDir(vendorRoot)
	contractcheck.FailErr(t, "read vendored rule trees", err)
	var onDisk []string
	for _, entry := range entries {
		if entry.IsDir() {
			onDisk = append(onDisk, entry.Name())
		}
	}
	if len(onDisk) == 0 {
		t.Fatalf("no vendored rule trees under %s", vendorRoot)
	}
	prov, err := scantest.LoadRulesProvenance()
	contractcheck.FailErr(t, "scantest.LoadRulesProvenance failed", err)
	declared := make([]string, 0, len(prov.Vendors))
	for _, vendor := range prov.Vendors {
		declared = append(declared, vendor.ID)
	}
	slices.Sort(onDisk)
	slices.Sort(declared)
	if !slices.Equal(declared, onDisk) {
		t.Fatalf("provenance vendors = %v, vendored rule trees = %v", declared, onDisk)
	}
}

func TestRulesProvenanceVendorMIT(t *testing.T) {
	t.Parallel()
	prov, err := scantest.LoadRulesProvenance()
	contractcheck.FailErr(t, "scantest.LoadRulesProvenance failed", err)
	if prov.Lycaon.License != "CC-BY-4.0" {
		t.Fatalf("lycaon license = %q", prov.Lycaon.License)
	}
	if prov.Lycaon.Origin != scantest.LycaonProvenanceOriginBundledInRepo {
		t.Fatalf("lycaon origin = %q, want %q", prov.Lycaon.Origin, scantest.LycaonProvenanceOriginBundledInRepo)
	}
	if len(prov.Vendors) != len(wantRulesProvenanceVendorIDs) {
		t.Fatalf("vendor catalog count = %d, want %d", len(prov.Vendors), len(wantRulesProvenanceVendorIDs))
	}
	for _, vendor := range prov.Vendors {
		if strings.ToUpper(vendor.License) != "MIT" {
			t.Fatalf("vendor catalog %q license = %q, want MIT", vendor.ID, vendor.License)
		}
		if vendor.Commit == "" {
			t.Fatalf("vendor catalog %q missing commit pin", vendor.ID)
		}
	}
}
