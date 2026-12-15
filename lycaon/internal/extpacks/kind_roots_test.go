package extpacks

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/contribution"
)

// Every root's properties come from its declared entry, and every root is
// reachable by unit id.
func TestEveryKindRootReadsItsDeclaredEntry(t *testing.T) {
	seen := map[string]bool{}
	for _, spec := range kindRoots {
		if seen[spec.Root] {
			t.Fatalf("root %s is declared twice", spec.Root)
		}
		seen[spec.Root] = true
		if spec.Scope == 0 || spec.UnitID == nil {
			t.Fatalf("root %s declares no scope or unit-id rule", spec.Root)
		}
		if ProjectScope(spec.Root) != spec.Scope || ProviderScoped(spec.Root) != spec.ProviderScoped {
			t.Errorf("root %s: accessors disagree with its entry", spec.Root)
		}
		member := spec.Root + "/member"
		if KindRootForUnitID(member) != spec.Root || !isUnitID(member) {
			t.Errorf("%s does not resolve to root %s", member, spec.Root)
		}
		if spec.ProviderScoped {
			for _, leaf := range []string{"x.yaml", "x/SKILL.md", "x/y.yaml"} {
				if id := UnitIDFor("", spec.Root+"/"+leaf); id != "" {
					t.Errorf("provider-scoped %s gave %q without a pack", spec.Root, id)
				}
			}
		}
	}
	for _, unknown := range []string{"unknown", "unknown/x.yaml", "scanners/x.yaml"} {
		if KindRootForUnitID(unknown) != "" || ProjectScope(unknown) != 0 || UnitIDFor("acme/p", unknown) != "" || isUnitID(unknown) {
			t.Errorf("unknown path %s resolved to a root", unknown)
		}
	}
}

func TestContributionUnitIDsAreProviderScoped(t *testing.T) {
	for _, spec := range kindRoots {
		if _, ok := contribution.KindForUnitRoot(spec.Root); !ok {
			continue
		}
		if got, want := UnitIDFor("acme/p", spec.Root+"/name.yaml"), spec.Root+"/acme/p"+ProviderSeparator+"name"; got != want {
			t.Errorf("%s unit id = %q, want %q", spec.Root, got, want)
		}
		for _, rel := range []string{spec.Root + "/name.yml", spec.Root + "/a/name.yaml", spec.Root + "/.yaml"} {
			if got := UnitIDFor("acme/p", rel); got != "" {
				t.Errorf("%s gave unit id %q", rel, got)
			}
		}
	}
}

func TestStemUnitIDTrimsEachDeclaredExtension(t *testing.T) {
	rule := stemUnitID(".yaml", ".yml", ".md")
	for rel, want := range map[string]string{
		"approvals/a.yaml":    "approvals/a",
		"approvals/a.md.yaml": "approvals/a",
		"approvals/a.json":    "",
	} {
		if got := rule("", rel, strings.Split(rel, "/")); got != want {
			t.Errorf("%s → %q, want %q", rel, got, want)
		}
	}
}
