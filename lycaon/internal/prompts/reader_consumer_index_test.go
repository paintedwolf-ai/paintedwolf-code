package prompts_test

import (
	"context"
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

	if len(idx1.Scalars) == 0 || len(idx1.Families) == 0 {
		t.Fatalf("expected non-empty scalar (%d) and family (%d) consumer indices", len(idx1.Scalars), len(idx1.Families))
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
	if len(idx1.ConsumersForScalar("has_git")) == 0 {
		t.Fatal("expected shipped template consumers for has_git")
	}
	if len(idx1.ConsumersForFamily(prompts.ReaderFamilyProfileHas.Pattern)) == 0 {
		t.Fatal("expected shipped template consumers for profile_has_{tool}")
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
