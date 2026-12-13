package programtest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGenerateScaleCorpusDeterministic(t *testing.T) {
	m1 := GenerateScaleCorpus(t, t.TempDir(), ScaleCorpusOptions{
		Dirs:             10,
		FilesPerDir:      10,
		TargetCount:      5,
		SharedPrefixDecl: 25,
		IncludeDecoys:    true,
	})
	m2 := GenerateScaleCorpus(t, t.TempDir(), ScaleCorpusOptions{
		Dirs:             10,
		FilesPerDir:      10,
		TargetCount:      5,
		SharedPrefixDecl: 25,
		IncludeDecoys:    true,
	})
	if m1.FixtureSHA256 == "" || m1.FixtureSHA256 != m2.FixtureSHA256 {
		t.Fatalf("scale corpus hash not deterministic: %q vs %q", m1.FixtureSHA256, m2.FixtureSHA256)
	}
	if m1.Files != 100 || len(m1.TargetPaths) != 5 || len(m1.PrefixDeclPaths) != 25 {
		t.Fatalf("unexpected scale corpus counts: files=%d targets=%d prefix=%d", m1.Files, len(m1.TargetPaths), len(m1.PrefixDeclPaths))
	}
	if m1.SiblingDir == "" || m1.DeniedDir == "" {
		t.Fatalf("expected sibling and denied decoy dirs to be populated")
	}
}

func TestGenerateAdversarialCorpus(t *testing.T) {
	m := GenerateAdversarialCorpus(t, t.TempDir())
	if m.DeterministicHash == "" {
		t.Fatal("expected non-empty deterministic hash")
	}
}

func TestCompatibilityInventoriesFrozenAndComplete(t *testing.T) {
	fzfInv, err := LoadFzfInventory()
	testutil.FailErr(t, "load fzf inventory", err)
	if fzfInv.UpstreamVersion != "v0.73.1" || fzfInv.UpstreamCommit != "ce4bef75954bebd87e0886435bcf8c6904328ab0" {
		t.Fatalf("unexpected fzf pin: %s %s", fzfInv.UpstreamVersion, fzfInv.UpstreamCommit)
	}
	if len(fzfInv.Flags) < 150 {
		t.Fatalf("expected full fzf flag inventory, got %d", len(fzfInv.Flags))
	}
	for _, f := range fzfInv.Flags {
		if f.Canonical == "" || f.Owner == "" || len(f.Modes) == 0 || f.UpstreamRef == "" || f.ComparisonID == "" {
			t.Fatalf("incomplete fzf inventory row: %+v", f)
		}
	}
	for _, p := range fzfInv.HostPolicyDifferences {
		if p.ExistingRule == "" || p.Trigger == "" || p.AllowedFixture == "" || p.DeniedFixture == "" {
			t.Fatalf("incomplete fzf host-policy difference: %+v", p)
		}
	}

	rtInv, err := LoadReadtagsInventory()
	testutil.FailErr(t, "load readtags inventory", err)
	if rtInv.UpstreamVersion != "v6.2.0" || rtInv.UpstreamCommit != "74ff528625fa9d2240e685a3b6e6eaf63c1f8430" {
		t.Fatalf("unexpected readtags pin: %s %s", rtInv.UpstreamVersion, rtInv.UpstreamCommit)
	}
	if len(rtInv.Options) < 20 {
		t.Fatalf("expected complete readtags options, got %d", len(rtInv.Options))
	}
	for _, kind := range []string{"filter", "sorter", "formatter"} {
		if len(rtInv.DSLTerms[kind]) < 40 {
			t.Fatalf("expected complete readtags %s DSL terms, got %d", kind, len(rtInv.DSLTerms[kind]))
		}
	}

	oracles, err := LoadUpstreamOracles()
	testutil.FailErr(t, "load upstream oracles", err)
	if len(oracles.Oracles) < 20 {
		t.Fatalf("expected pinned upstream oracle cases, got %d", len(oracles.Oracles))
	}
	for _, o := range oracles.Oracles {
		if o.Source != "upstream_oracle" || o.Gate == "" || o.Command == "" {
			t.Fatalf("invalid oracle case: %+v", o)
		}
	}
}
