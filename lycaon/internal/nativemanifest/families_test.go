package nativemanifest_test

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBundledFamiliesValid(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "nativemanifest.Load", err)
	if err := cfg.ValidateFamilies(); err != nil {
		t.Fatalf("ValidateFamilies: %v", err)
	}
	for _, want := range []string{"terminal", "page"} {
		if len(cfg.FamilyMembers(want)) == 0 {
			t.Fatalf("missing family %s", want)
		}
	}
}

func TestValidateFamiliesRejectsOverlapAndUnknown(t *testing.T) {
	cfg := nativemanifest.Config{
		ApprovalReversibility: map[string]string{"command": nativemanifest.TierRecoverable},
		Families: map[string][]string{
			"command": {"command", "missing"},
			"other":   {"page_open"},
		},
		ResourceImplied: map[string][]string{"not_a_fact": {"page_open"}},
	}
	err := cfg.ValidateFamilies()
	if err == nil {
		t.Fatal("expected invalid families")
	}
	got := err.Error()
	for _, want := range []string{"missing", "command in families", "unknown fact"} {
		if !strings.Contains(got, want) {
			t.Fatalf("error %q missing %q", got, want)
		}
	}
}

func TestImpliedControlsBelongToOneResourceFamily(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native manifest", err)
	testutil.FailErr(t, "validate bundled families", cfg.ValidateFamilies())

	exclusive := nativemanifest.ExclusiveImplied(cfg.ResourceImplied)
	for fact, tools := range cfg.ResourceImplied {
		for i, tool := range tools {
			mutated := cfg
			mutated.ResourceImplied = maps.Clone(cfg.ResourceImplied)
			for _, duplicate := range []string{tool, " " + tool + " "} {
				mutated.ResourceImplied[fact] = append(slices.Clone(tools), duplicate)
				if mutated.ValidateFamilies() == nil {
					t.Errorf("%s accepted a duplicate %q", fact, duplicate)
				}
			}
			shared := false
			for other, members := range cfg.ResourceImplied {
				shared = shared || other != fact && slices.Contains(members, tool)
			}
			if slices.Contains(exclusive[fact], tool) == shared {
				t.Errorf("%s: wrong control identity for %q, shared=%v", fact, tool, shared)
			}
			if shared {
				continue
			}
			mutated.ResourceImplied[fact] = slices.Delete(slices.Clone(tools), i, i+1)
			if mutated.ValidateFamilies() == nil {
				t.Errorf("%s accepted an incomplete control family without %q", fact, tool)
			}
		}
	}
}

func TestValidateFamiliesRejectsLauncherInControlFamily(t *testing.T) {
	tools := []string{"terminal_open", "terminal_send", "terminal_close", "wait", "command", "page_act"}
	tiers := map[string]string{}
	for _, name := range tools {
		tiers[name] = nativemanifest.TierReversible
	}
	valid := nativemanifest.Config{
		ApprovalReversibility: tiers,
		Families: map[string][]string{
			"terminal": {"terminal_send", "terminal_close"},
			"page":     {"page_act"},
		},
		ResourceImplied: map[string][]string{
			nativemanifest.ResourceFactTerminals: {"terminal_send", "terminal_close", "wait"},
			nativemanifest.ResourceFactPages:     {"page_act", "wait"},
		},
		LaunchersByResource: map[string][]string{
			nativemanifest.ResourceFactTerminals: {"terminal_open"},
			nativemanifest.ResourceFactPages:     {"page_open"},
		},
	}
	testutil.FailErr(t, "controls in one family", valid.ValidateFamilies())

	withLauncher := valid
	withLauncher.Families = map[string][]string{
		"terminal": {"terminal_open", "terminal_send", "terminal_close"},
		"page":     {"page_act"},
	}
	split := valid
	split.Families = map[string][]string{
		"terminal": {"terminal_send"},
		"page":     {"page_act"},
	}
	unstarted := valid
	unstarted.LaunchersByResource = map[string][]string{nativemanifest.ResourceFactPages: {"page_open"}}
	for name, cfg := range map[string]nativemanifest.Config{"launcher in family": withLauncher, "controls split": split, "no launcher": unstarted} {
		err := cfg.ValidateFamilies()
		if err == nil || !strings.Contains(err.Error(), nativemanifest.ResourceFactTerminals) {
			t.Fatalf("%s: err = %v, want a fault naming %s", name, err, nativemanifest.ResourceFactTerminals)
		}
	}
}
