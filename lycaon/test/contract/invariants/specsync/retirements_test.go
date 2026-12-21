package specsync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
)

func TestGeneratedNativeToolContractsFreshnessDetectsLiveAndRetirementDrift(t *testing.T) {
	moduleRoot := configlayout.FindModuleRoot()
	clean := defaultGeneratedContractPaths(moduleRoot)

	// 1. Real tree passes authoritative --check cleanly.
	if err := checkGeneratedNativeToolContracts(t.Context(), moduleRoot, clean); err != nil {
		t.Fatalf("clean tree failed authoritative generation check: %v", err)
	}

	// 2. Altered live contract with UNCHANGED tool names must fail --check.
	t.Run("altered_live_contract_unchanged_names", func(t *testing.T) {
		raw, err := os.ReadFile(clean.contractsGo)
		if err != nil {
			t.Fatalf("read %s: %v", clean.contractsGo, err)
		}
		src := string(raw)
		var mutated string
		switch {
		case strings.Contains(src, "AskAllowed: true"):
			mutated = strings.Replace(src, "AskAllowed: true", "AskAllowed: false", 1)
		case strings.Contains(src, "BoundedInProcess: true"):
			mutated = strings.Replace(src, "BoundedInProcess: true", "BoundedInProcess: false", 1)
		default:
			t.Fatal("could not locate a live contract boolean field to mutate in contracts.generated.go")
		}
		tmpContracts := filepath.Join(t.TempDir(), "contracts.generated.go")
		if err := os.WriteFile(tmpContracts, []byte(mutated), 0o600); err != nil {
			t.Fatalf("write mutated contracts: %v", err)
		}
		drifted := clean
		drifted.contractsGo = tmpContracts
		if err := checkGeneratedNativeToolContracts(t.Context(), moduleRoot, drifted); err == nil {
			t.Fatal("altered live contract with unchanged tool names went undetected")
		}
	})

	// 3. Altered retirement successor in agent-public-retirements.json must fail --check.
	t.Run("drifted_retirement_catalog", func(t *testing.T) {
		raw, err := os.ReadFile(clean.retirements)
		if err != nil {
			t.Fatalf("read %s: %v", clean.retirements, err)
		}
		src := string(raw)
		if !strings.Contains(src, `"summarize"`) {
			t.Fatal("expected summarize in agent-public-retirements.json")
		}
		mutated := strings.Replace(src, `"summarize": [`, `"summarize_drifted": [`, 1)
		tmpRet := filepath.Join(t.TempDir(), "agent-public-retirements.json")
		if err := os.WriteFile(tmpRet, []byte(mutated), 0o600); err != nil {
			t.Fatalf("write mutated retirements: %v", err)
		}
		drifted := clean
		drifted.retirements = tmpRet
		if err := checkGeneratedNativeToolContracts(t.Context(), moduleRoot, drifted); err == nil {
			t.Fatal("drifted retirement catalog went undetected")
		}
	})
}
