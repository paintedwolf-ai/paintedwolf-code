package specsync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestCheckRetirementsAndContractsDriftDetectsSeededDrift(t *testing.T) {
	repoRoot := filepath.Dir(configlayout.FindModuleRoot())
	retirementsJSON, err := os.ReadFile(filepath.Join(repoRoot, retirementsSchemaPath))
	if err != nil {
		t.Fatalf("read %s: %v", retirementsSchemaPath, err)
	}
	baselinesJSON, err := os.ReadFile(filepath.Join(repoRoot, releasedBaselinesPath))
	if err != nil {
		t.Fatalf("read %s: %v", releasedBaselinesPath, err)
	}
	cfg, err := nativemanifest.Load()
	if err != nil {
		t.Fatalf("load nativemanifest: %v", err)
	}

	compiled := make(map[string]toolcontract.Retirement)
	for _, name := range toolcontract.RetiredNames() {
		if ret, ok := toolcontract.Retired(name); ok {
			compiled[name] = ret
		}
	}

	// 1. Clean tree passes with zero violations.
	if got := checkRetirementsAndContractsDrift(retirementsJSON, compiled, cfg, baselinesJSON); len(got) != 0 {
		t.Fatalf("clean tree reported drift: %v", got)
	}

	// 2. Seeded drift: drop a compiled retirement -> must fail.
	missingCompiled := make(map[string]toolcontract.Retirement, len(compiled))
	var dropped string
	for k, v := range compiled {
		if dropped == "" {
			dropped = k
			continue
		}
		missingCompiled[k] = v
	}
	if got := checkRetirementsAndContractsDrift(retirementsJSON, missingCompiled, cfg, baselinesJSON); len(got) == 0 || !strings.Contains(got[0], dropped) {
		t.Fatalf("seeded missing compiled retirement %q went undetected: %v", dropped, got)
	}

	// 3. Seeded drift: mutate a successor -> must fail.
	mutated := make(map[string]toolcontract.Retirement, len(compiled))
	for k, v := range compiled {
		mutated[k] = v
	}
	mutated[dropped] = toolcontract.Retirement{Successors: []string{"nonexistent_successor"}}
	if got := checkRetirementsAndContractsDrift(retirementsJSON, mutated, cfg, baselinesJSON); len(got) == 0 || !strings.Contains(got[0], "drifted") {
		t.Fatalf("seeded successor drift for %q went undetected: %v", dropped, got)
	}

	// 4. Seeded drift: extra stale compiled retirement not in schema -> must fail.
	extra := make(map[string]toolcontract.Retirement, len(compiled)+1)
	for k, v := range compiled {
		extra[k] = v
	}
	extra["ghost_retired_tool"] = toolcontract.Retirement{Successors: []string{"command"}}
	if got := checkRetirementsAndContractsDrift(retirementsJSON, extra, cfg, baselinesJSON); len(got) == 0 || !strings.Contains(got[0], "ghost_retired_tool") {
		t.Fatalf("seeded extra compiled retirement went undetected: %v", got)
	}
}
