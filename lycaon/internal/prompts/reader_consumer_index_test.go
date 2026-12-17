package prompts

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

func TestResolveReferenceAndIndexReaderFactConsumers(t *testing.T) {
	eff, err := extpacks.ResolveStockCatalog(context.Background(), nil)
	testutil.FailErr(t, "ResolveStockCatalog", err)

	vocab, err := BuildReaderFactVocabulary(eff)
	testutil.FailErr(t, "BuildReaderFactVocabulary", err)

	firstTool := firstSortedKey(t, vocab.Tools)
	firstReceiptTool := firstSortedKey(t, vocab.ReceiptTools)
	firstEvidenceKind := firstSortedKey(t, vocab.EvidenceKinds)

	cases := []struct {
		ref      string
		wantOK   bool
		wantKind ReaderBindingKind
		wantName string
	}{
		{ref: "session_mode", wantOK: true, wantKind: ReaderBindingScalar, wantName: "session_mode"},
		{ref: "caps.vision", wantOK: true, wantKind: ReaderBindingScalar, wantName: "caps.vision"},
		{ref: "profile_has_" + firstTool, wantOK: true, wantKind: ReaderBindingFamily, wantName: ReaderFamilyProfileHas.Pattern},
		{ref: "can_run.git", wantOK: true, wantKind: ReaderBindingFamily, wantName: ReaderFamilyCanRun.Pattern},
		{ref: "can_run", wantOK: true, wantKind: ReaderBindingFamily, wantName: ReaderFamilyCanRun.Pattern},
		{ref: "receipt_kind." + firstReceiptTool, wantOK: true, wantKind: ReaderBindingFamily, wantName: ReaderFamilyReceiptKind.Pattern},
		{ref: "mints." + firstEvidenceKind, wantOK: true, wantKind: ReaderBindingFamily, wantName: ReaderFamilyMints.Pattern},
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

	if _, err := IndexReaderFactConsumers(nil); err == nil {
		t.Fatal("expected error for nil effective catalog")
	}

	idx1, err := IndexReaderFactConsumers(eff)
	testutil.FailErr(t, "IndexReaderFactConsumers #1", err)
	idx2, err := IndexReaderFactConsumers(eff)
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
	if len(idx1.ConsumersForFamily(ReaderFamilyProfileHas.Pattern)) == 0 {
		t.Fatal("expected shipped template consumers for profile_has_{tool}")
	}

	// Raw references are captured before declared-only filtering.
	cloned := *eff
	cloned.Loaded = make(map[string]extpacks.UnitEffective, len(eff.Loaded)+1)
	for k, v := range eff.Loaded {
		cloned.Loaded[k] = v
	}
	extpackstest.AddMarkdown(&cloned, "painted-wolf/platform", "agents/prompts/raw_probe.md", "{{ paintedwolf.hunk_count }} {{ unrelated_local_var }}")
	probeIdx, err := IndexReaderFactConsumers(&cloned)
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
	refDir := filepath.Join(skillDir, "references")
	testutil.FailErr(t, "mkdir skill references", os.MkdirAll(refDir, 0o755))
	skillMD := "---\nname: probe-skill\ndescription: Probe skill\n---\nbody\n"
	testutil.FailErr(t, "write SKILL.md", os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o600))
	resPath := filepath.Join(refDir, "extra.md")
	testutil.FailErr(t, "write references/extra.md", os.WriteFile(resPath, []byte("{{ has_git }}\n"), 0o600))

	// Attach the on-disk skill unit to the existing painted-wolf/platform stock pack.
	packs := make([]extpacks.PackContent, len(basePacks))
	copy(packs, basePacks)
	attached := false
	for i := range packs {
		if packs[i].Manifest.ID == "painted-wolf/platform" {
			packs[i].Units = append(append([]extpacks.InventoriedUnit(nil), packs[i].Units...), extpacks.InventoriedUnit{
				ID:      "skills/probe-skill",
				Kind:    "skills",
				Path:    extpacks.OnDisk(filepath.Join(skillDir, "SKILL.md")),
				Content: []byte(skillMD),
			})
			attached = true
			break
		}
	}
	if !attached {
		t.Fatal("painted-wolf/platform stock pack not found")
	}
	eff := extpacks.Resolve(context.Background(), extpacks.ResolveInput{
		Packs:   packs,
		Desired: extpacks.EmptyDesired(),
	})

	// Positive control: references/extra.md is discovered and indexed before removal.
	idx, err := IndexReaderFactConsumers(eff)
	testutil.FailErr(t, "IndexReaderFactConsumers with readable resource", err)
	if !slices.Contains(idx.ConsumersForScalar("has_git"), "skills/probe-skill/references/extra.md") {
		t.Fatalf("expected skills/probe-skill/references/extra.md in has_git consumers, got %v", idx.ConsumersForScalar("has_git"))
	}

	// Deterministic failure control: inventory the loaded skill, remove references/extra.md,
	// and verify the shared stock-skill indexing helper fails instead of skipping the missing file.
	loadedSkills, _ := extpacks.LoadEffectiveSkills(eff)
	testutil.FailErr(t, "remove references/extra.md", os.Remove(resPath))
	if err := indexStockSkillConsumers(eff, loadedSkills, func(string, string) {}); err == nil {
		t.Fatal("expected indexStockSkillConsumers to fail when an inventoried stock skill resource is missing")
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
