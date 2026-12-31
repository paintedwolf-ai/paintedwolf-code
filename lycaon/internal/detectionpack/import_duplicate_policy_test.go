package detectionpack

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestImportDuplicatePolicyMatchesCatalogPrecedenceCaseInsensitiveAndKeepsWarnings(t *testing.T) {
	t.Parallel()
	cfg := t.TempDir()
	shipped := shippedPacks(t)
	var shippedPackID, shippedRuleID, shippedRuleSlug string
	for _, p := range shipped {
		if p.ID > "aaa" && len(p.Rules) > 0 {
			shippedPackID = p.ID
			shippedRuleID = p.Rules[0].ID
			shippedRuleSlug = p.Rules[0].Slug
			break
		}
	}
	if shippedPackID == "" || shippedRuleID == "" {
		t.Fatal("expected a shipped pack sorting after aaa")
	}

	upperID := strings.ToUpper(shippedRuleID)
	src := filepath.Join(t.TempDir(), "aaa")
	writeMinimalPack(t, src, "aaa", map[string]string{
		"stolen": `title: Stolen
id: ` + upperID + `
description: collides with shipped rule despite sorting before it
logsource: {product: lycaon, service: tool_exec}
level: high
detection:
  sel: {Image: custombin}
  condition: sel
`,
	})

	res, err := ImportPack(cfg, shipped, ImportRequest{SourcePath: src, DryRun: true})
	testutil.FailErr(t, "ImportPack dry-run", err)
	if len(res.Pack.Rules) != 1 {
		t.Fatalf("rules = %+v, want 1", res.Pack.Rules)
	}
	got := res.Pack.Rules[0]
	if got.ID != upperID {
		t.Fatalf("stored rule ID = %q, want preserved spelling %q", got.ID, upperID)
	}
	if got.Supported {
		t.Fatalf("imported pack aaa rule unexpectedly stayed supported against shipped %s/%s", shippedPackID, shippedRuleSlug)
	}
	if !strings.Contains(got.UnsupportedReason, shippedPackID) || !strings.Contains(got.UnsupportedReason, shippedRuleSlug) {
		t.Fatalf("UnsupportedReason = %q, want mention of %s and %s", got.UnsupportedReason, shippedPackID, shippedRuleSlug)
	}
	foundWarning := false
	for _, w := range res.Pack.LoadWarnings {
		if strings.Contains(w, "pack aaa rule stolen") && strings.Contains(w, shippedPackID) {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("LoadWarnings = %v, want duplicate rule warning for pack aaa", res.Pack.LoadWarnings)
	}
}

func TestMarkDuplicateRuleIDsPreservesExistingUnsupportedReason(t *testing.T) {
	t.Parallel()
	const existingReason = "unsupported logsource product"
	packs := []Pack{
		{
			ID: "shipped-pack", Source: SourceBundled, Enabled: true,
			Rules: []Rule{{ID: "aaaa1111-1111-4111-8111-111111111111", Slug: "incumbent", Supported: true}},
		},
		{
			ID: "aaa", Source: SourceDevice, Enabled: true,
			Rules: []Rule{
				{ID: "AAAA1111-1111-4111-8111-111111111111", Slug: "already-bad", Supported: false, UnsupportedReason: existingReason},
				{ID: "bbbb2222-2222-4222-8222-222222222222", Slug: "dup-bad", Supported: false, UnsupportedReason: existingReason},
				{ID: "BBBB2222-2222-4222-8222-222222222222", Slug: "dup-good", Supported: true},
			},
		},
	}

	warnings := markDuplicateRuleIDs(packs)
	if len(warnings) != 3 {
		t.Fatalf("warnings = %v, want 3 duplicate warnings", warnings)
	}
	if !packs[0].Rules[0].Supported {
		t.Fatal("incumbent rule should remain supported")
	}
	if packs[1].Rules[0].UnsupportedReason != existingReason {
		t.Fatalf("cross-pack unsupported rule reason = %q, want %q", packs[1].Rules[0].UnsupportedReason, existingReason)
	}
	if packs[1].Rules[1].UnsupportedReason != existingReason {
		t.Fatalf("intra-pack unsupported rule reason = %q, want %q", packs[1].Rules[1].UnsupportedReason, existingReason)
	}
	if packs[1].Rules[2].Supported || !strings.Contains(packs[1].Rules[2].UnsupportedReason, "duplicate rule id inside this pack") {
		t.Fatalf("intra-pack supported duplicate = %+v, want marked inactive with duplicate reason", packs[1].Rules[2])
	}
}
