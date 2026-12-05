package contract

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// To replay the digests on 8a77fff334c9cd8ee87b647002bc0c93691d05d6, copy
// this file and testdata/native-secret-guidance.sha256 into the same package.
// Use the predecessor's unchanged rule files and stock formatter:
//
//	./task test:digest -- ./test/contract/agentcontext \
//	  -run '^TestNativeSecretGuidanceMatchesPredecessor$/pinned_inputs' -count=1 -v
//
// The second subtest checks the actual scenarios shipped with the new rules.
func TestNativeSecretGuidanceMatchesPredecessor(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load stock guidance", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(contractcheck.BundledPromptEngineForRoot(t)))
	formatter := guidance.NewStaticRejectFormatter(cfg)
	controls, err := os.ReadFile("testdata/native-secret-guidance.sha256")
	contractcheck.FailErr(t, "load predecessor controls", err)
	for _, row := range strings.Split(strings.TrimSpace(string(controls)), "\n") {
		fields := strings.Fields(row)
		if len(fields) != 3 {
			t.Fatal("invalid predecessor digest")
		}
		code, tool, want := fields[0], fields[1], fields[2]
		check := func(t *testing.T, vars map[string]any) {
			t.Helper()
			text, err := formatter.Format(code, vars)
			contractcheck.FailErr(t, "render native control", err)
			got := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
			t.Logf("%s %s", code, got)
			if got != want {
				t.Errorf("native render %s digest %s; want %s", code, got, want)
			}
		}
		t.Run("pinned_inputs/"+code, func(t *testing.T) {
			check(t, map[string]any{
				"profile": "implement", "tool": tool, "python_guest": false,
				"python_http_request": false, "secret_variable": "API_KEY",
				"secret_variables": []any{"DB_PASS"},
			})
		})
		t.Run("shipped_scenarios/"+code, func(t *testing.T) {
			entry := cfg.HintCodes[code]
			for _, scenario := range entry.Scenarios {
				if scenario.ID == "native_with_variables" {
					check(t, guidance.ScenarioVars(entry, scenario))
					return
				}
			}
			t.Fatalf("%s missing native control", code)
		})
	}
}
