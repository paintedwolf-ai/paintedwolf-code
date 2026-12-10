package secretmatch

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	gconfig "github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
	"github.com/zricethezav/gitleaks/v8/detect/budget"
	"github.com/zricethezav/gitleaks/v8/regexp"
)

// Refuse the normalized backing store on each pass. A later decode pass
// must discard findings already produced by the raw pass.
func TestFoldAdmissionIsTerminalOnEveryPass(t *testing.T) {
	t.Parallel()
	const literal = "fixture_value_demo"
	rule := gconfig.Rule{RuleID: "fixture", Regex: regexp.MustCompile("(?i)" + literal), Keywords: []string{literal}}
	cfg := gconfig.Config{Rules: map[string]gconfig.Rule{rule.RuleID: rule}, Keywords: map[string]struct{}{literal: {}}}
	d := detect.NewDetector(cfg)
	d.MaxDecodeDepth = 1
	prefix := literal + " \xff: "
	word := strings.ToUpper(literal)
	raw := prefix + hex.EncodeToString([]byte(word))
	unfolded := prefix + word
	//nolint:staticcheck // DetectBounded takes the source fragment.
	fragment := detect.Fragment{Raw: raw}
	limits := budget.Limits{MaxInputBytes: 1 << 20, MaxAllocationBytes: 32 << 20, MaxWork: 1 << 30, MaxMatches: 256}
	found, err := d.DetectBounded(t.Context(), fragment, limits)
	seen := map[string]bool{}
	for _, finding := range found {
		seen[finding.Secret] = true
	}
	if err != nil || !seen[literal] || !seen[word] {
		t.Fatalf("raw and encoded occurrences: findings=%v err=%v", found, err)
	}
	refused := errors.New("fold reservation refused")
	for _, pass := range []string{raw, unfolded} {
		bytes := int64(len(gconfig.FoldKeyword(pass)))
		limits.Reserve = func(n int64) error {
			if n == bytes {
				return refused
			}
			return nil
		}
		if pass == unfolded {
			d.MaxDecodeDepth = 0
			first, firstErr := d.DetectBounded(t.Context(), fragment, limits)
			if firstErr != nil || len(first) != 1 || first[0].Secret != literal {
				t.Fatalf("before decode: findings=%v err=%v", first, firstErr)
			}
			d.MaxDecodeDepth = 1
		}
		got, err := d.DetectBounded(t.Context(), fragment, limits)
		if !errors.Is(err, refused) || got != nil {
			t.Fatalf("refusal of %d normalized bytes returned findings=%v err=%v", bytes, got, err)
		}
	}
}
