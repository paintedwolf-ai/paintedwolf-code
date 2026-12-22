package contract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Structural rewrite rejection codes retired with code_rewrite are recorded in
// retirements rather than kept as unemitted active policy rules.
func TestRetiredStructuralRewriteRejectCodesAreRetired(t *testing.T) {
	t.Parallel()
	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load hint registry", err)
	raw, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t), "schemas/agent-public-retirements.json"))
	contractcheck.FailErr(t, "read retirements", err)
	var doc struct {
		Vocabularies struct {
			RejectionCodes map[string]any `json:"rejection_codes"`
		} `json:"vocabularies"`
	}
	contractcheck.FailErr(t, "parse retirements", json.Unmarshal(raw, &doc))
	for _, code := range []string{"STRUCTURAL_PATTERN_INVALID", "STRUCTURAL_LANG_UNKNOWN", "CODE_REWRITE_PATTERN_TOO_BROAD", "STRUCTURAL_APPLY_FAILED"} {
		if _, active := cfg.HintCodes[code]; active {
			t.Errorf("retired code %q still active in hint registry", code)
		}
		if _, retired := doc.Vocabularies.RejectionCodes[code]; !retired {
			t.Errorf("retired code %q missing from agent-public-retirements", code)
		}
	}
}
