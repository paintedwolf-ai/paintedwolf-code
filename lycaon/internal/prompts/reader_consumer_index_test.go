package prompts_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestResolveReferenceAndIndexReaderFactConsumers(t *testing.T) {
	eff, err := extpacks.ResolveStockCatalog(context.Background(), nil)
	testutil.FailErr(t, "ResolveStockCatalog", err)

	vocab, err := prompts.BuildReaderFactVocabulary(eff)
	testutil.FailErr(t, "BuildReaderFactVocabulary", err)

	firstTool := firstSortedKey(t, vocab.Tools)
	firstReceiptTool := firstSortedKey(t, vocab.ReceiptTools)
	firstEvidenceKind := firstSortedKey(t, vocab.EvidenceKinds)

	cases := []struct {
		ref      string
		wantOK   bool
		wantKind prompts.ReaderBindingKind
		wantName string
	}{
		{ref: "session_mode", wantOK: true, wantKind: prompts.ReaderBindingScalar, wantName: "session_mode"},
		{ref: "caps.vision", wantOK: true, wantKind: prompts.ReaderBindingScalar, wantName: "caps.vision"},
		{ref: "profile_has_" + firstTool, wantOK: true, wantKind: prompts.ReaderBindingFamily, wantName: prompts.ReaderFamilyProfileHas.Pattern},
		{ref: "can_run.git", wantOK: true, wantKind: prompts.ReaderBindingFamily, wantName: prompts.ReaderFamilyCanRun.Pattern},
		{ref: "can_run", wantOK: true, wantKind: prompts.ReaderBindingFamily, wantName: prompts.ReaderFamilyCanRun.Pattern},
		{ref: "receipt_kind." + firstReceiptTool, wantOK: true, wantKind: prompts.ReaderBindingFamily, wantName: prompts.ReaderFamilyReceiptKind.Pattern},
		{ref: "mints." + firstEvidenceKind, wantOK: true, wantKind: prompts.ReaderBindingFamily, wantName: prompts.ReaderFamilyMints.Pattern},
		{ref: "profile_has_not_a_real_tool_xyz", wantOK: false},
		{ref: "", wantOK: false},
	}
	for _, tc := range cases {
		kind, name, ok := vocab.ResolveReference(tc.ref)
		if ok != tc.wantOK || kind != tc.wantKind || name != tc.wantName {
			t.Fatalf("ResolveReference(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.ref, kind, name, ok, tc.wantKind, tc.wantName, tc.wantOK)
		}
	}

	if _, err := prompts.IndexReaderFactConsumers(nil); err == nil {
		t.Fatal("expected error for nil effective catalog")
	}

	idx1, err := prompts.IndexReaderFactConsumers(eff)
	testutil.FailErr(t, "IndexReaderFactConsumers #1", err)
	idx2, err := prompts.IndexReaderFactConsumers(eff)
	testutil.FailErr(t, "IndexReaderFactConsumers #2", err)

	if len(idx1.Scalars) == 0 || len(idx1.Families) == 0 || len(idx1.Raw) == 0 {
		t.Fatalf("expected non-empty scalar (%d), family (%d), and raw (%d) consumer indices", len(idx1.Scalars), len(idx1.Families), len(idx1.Raw))
	}
	for name, c1 := range idx1.Scalars {
		if !slices.Equal(c1, idx2.Scalars[name]) {
			t.Fatalf("non-deterministic scalar consumers for %s", name)
		}
	}
	for pat, c1 := range idx1.Families {
		if !slices.Equal(c1, idx2.Families[pat]) {
			t.Fatalf("non-deterministic family consumers for %s", pat)
		}
	}
	if len(idx1.ConsumersForScalar("has_git")) == 0 || !idx1.HasDeclaredScalar("has_git") {
		t.Fatal("expected shipped template consumers and declared scalar marker for has_git")
	}
	if idx1.HasDeclaredScalar("unrelated_local_var") {
		t.Fatal("unrelated_local_var unexpectedly marked as declared Reader scalar")
	}
	if len(idx1.ConsumersForFamily(prompts.ReaderFamilyProfileHas.Pattern)) == 0 {
		t.Fatal("expected shipped template consumers for profile_has_{tool}")
	}

	// Raw references are captured before declared-only filtering.
	cloned := *eff
	cloned.Loaded = make(map[string]extpacks.UnitEffective, len(eff.Loaded)+1)
	for k, v := range eff.Loaded {
		cloned.Loaded[k] = v
	}
	cloned.Loaded["agents/prompts/raw_probe.md"] = extpacks.UnitEffective{
		WinnerPackID: "painted-wolf/platform",
		Content:      []byte("{{ paintedwolf.hunk_count }} {{ unrelated_local_var }}"),
	}
	probeIdx, err := prompts.IndexReaderFactConsumers(&cloned)
	testutil.FailErr(t, "IndexReaderFactConsumers with raw probe", err)
	if !slices.Contains(probeIdx.RawConsumersFor("paintedwolf.hunk_count"), "agents/prompts/raw_probe.md") {
		t.Fatalf("RawConsumersFor(paintedwolf.hunk_count) = %v, want raw_probe.md", probeIdx.RawConsumersFor("paintedwolf.hunk_count"))
	}
	if !slices.Contains(probeIdx.RawConsumersFor("unrelated_local_var"), "agents/prompts/raw_probe.md") {
		t.Fatalf("RawConsumersFor(unrelated_local_var) = %v, want raw_probe.md", probeIdx.RawConsumersFor("unrelated_local_var"))
	}
	if probeIdx.HasDeclaredScalar("unrelated_local_var") {
		t.Fatal("unrelated_local_var should remain undeclared")
	}
}

func TestIndexReaderFactConsumersFailsOnMissingSkillResource(t *testing.T) {
	basePacks, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "DiscoverStockContent", err)

	tmpDir := t.TempDir()
	skillDir := filepath.Join(tmpDir, "skills", "probe-skill")
	testutil.FailErr(t, "mkdir skill", os.MkdirAll(skillDir, 0o755))
	skillMD := "---\nname: probe-skill\ndescription: Probe skill\n---\nbody\n"
	testutil.FailErr(t, "write SKILL.md", os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o600))
	resPath := filepath.Join(skillDir, "extra.md")
	testutil.FailErr(t, "write extra.md", os.WriteFile(resPath, []byte("{{ has_git }}\n"), 0o600))

	// Clone basePacks and attach a stock pack carrying our on-disk skill.
	packs := append([]extpacks.PackContent(nil), basePacks...)
	packs = append(packs, extpacks.PackContent{
		Pack: extpacks.Pack{
			ID:   "painted-wolf/probe-skill-pack",
			Root: extpacks.OnDisk(tmpDir),
		},
		Manifest: extpacks.Manifest{
			ManifestVersion: 1,
			ID:              "painted-wolf/probe-skill-pack",
			Name:            "Probe Skill Pack",
			Version:         "1.0.0",
			Compatibility:   extpacks.ManifestCompatibility{ExtensionAPI: "^1.0.0"},
		},
		Kind: extpacks.PackKindStock,
		Units: []extpacks.InventoriedUnit{
			{
				ID:      "skills/probe-skill",
				Kind:    "skills",
				Path:    extpacks.OnDisk(filepath.Join(skillDir, "SKILL.md")),
				Content: []byte(skillMD),
			},
		},
	})
	eff := extpacks.Resolve(context.Background(), extpacks.ResolveInput{
		Packs:   packs,
		Desired: extpacks.EmptyDesired(),
	})

	// Sanity check: succeeds while resource exists.
	idx, err := prompts.IndexReaderFactConsumers(eff)
	testutil.FailErr(t, "IndexReaderFactConsumers with readable resource", err)
	if !slices.Contains(idx.ConsumersForScalar("has_git"), "skills/probe-skill/extra.md") {
		t.Fatalf("expected skills/probe-skill/extra.md in has_git consumers, got %v", idx.ConsumersForScalar("has_git"))
	}

	// Replace resource with a dangling symlink so discovery sees the path but reading fails.
	testutil.FailErr(t, "remove resource", os.Remove(resPath))
	testutil.FailErr(t, "symlink missing target", os.Symlink(filepath.Join(skillDir, "missing-target.md"), resPath))
	if _, err := prompts.IndexReaderFactConsumers(eff); err == nil {
		t.Fatal("expected IndexReaderFactConsumers to fail when a stock skill resource cannot be read")
	}
}

func firstSortedKey(t *testing.T, m map[string]bool) string {
	t.Helper()
	var keys []string
	for k, ok := range m {
		if ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if len(keys) == 0 {
		t.Fatal("expected non-empty catalog domain map")
	}
	return keys[0]
}
