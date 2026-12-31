package decide

import (
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestShippedCatalogDeclaresEverySite(t *testing.T) {
	t.Parallel()
	catalog, err := LoadCatalog()
	testutil.FailErr(t, "load catalog", err)
	for _, site := range sites {
		p, ok := catalog.Policies[site]
		if !ok {
			t.Fatalf("site %s missing from the shipped catalog", site)
		}
		if p.Deadline <= 0 || p.MaxCandidates <= 0 || p.Chunk <= 0 {
			t.Fatalf("site %s carries an unusable policy: %+v", site, p)
		}
	}
	if catalog.Engine.Reference <= 0 {
		t.Fatalf("engine requirement = %+v", catalog.Engine)
	}
}

func TestParseCatalogRejectsUnknownAndMissingSites(t *testing.T) {
	t.Parallel()
	_, err := ParseCatalog([]byte("version: 3\nengine:\n  reference_ms: 1\nrerank:\n  nowhere:\n    enabled: true\n    deadline_ms: 1\n    max_candidates: 1\n    chunk: 1\n    weight: 1\n"))
	if err == nil {
		t.Fatal("unknown site must fail")
	}
	if !strings.Contains(err.Error(), "rerank.nowhere is not a reranking site") {
		t.Fatalf("unknown site fault missing: %v", err)
	}
	if !strings.Contains(err.Error(), "rerank.summarize_definitions is not declared") {
		t.Fatalf("missing site fault missing: %v", err)
	}
}

func catalogWith(referenceMS, deadlineMS string) string {
	var b strings.Builder
	b.WriteString("version: 3\nengine:\n  reference_ms: " + referenceMS + "\nrerank:\n")
	for _, site := range sites {
		b.WriteString("  " + string(site) + ":\n    enabled: true\n    deadline_ms: " + deadlineMS + "\n    max_candidates: 8\n    chunk: 4\n    weight: 0.5\n")
	}
	return b.String()
}

func TestParseCatalogValidatesBudgets(t *testing.T) {
	t.Parallel()
	good := catalogWith("50", "100")
	catalog, err := ParseCatalog([]byte(good))
	testutil.FailErr(t, "parse valid catalog", err)
	if p := catalog.Policies.For(SiteRepomapTags); p.Deadline != 100*time.Millisecond || p.MaxCandidates != 8 || p.Chunk != 4 || p.Weight != 0.5 || !p.Enabled {
		t.Fatalf("policy = %+v", p)
	}
	if catalog.Engine.Reference != 50*time.Millisecond {
		t.Fatalf("engine = %+v", catalog.Engine)
	}
	bad := strings.Replace(good, "chunk: 4", "chunk: 9", 1)
	if _, err := ParseCatalog([]byte(bad)); err == nil || !strings.Contains(err.Error(), "chunk must be in (0, max_candidates]") {
		t.Fatalf("oversized chunk accepted: %v", err)
	}
	if _, err := ParseCatalog([]byte(strings.Replace(good, "version: 3", "version: 2", 1))); err == nil {
		t.Fatal("wrong version accepted")
	}
	if _, err := ParseCatalog([]byte(good + "extra: 1\n")); err == nil {
		t.Fatal("unknown top-level key accepted")
	}
	if _, err := ParseCatalog([]byte(catalogWith("0", "100"))); err == nil || !strings.Contains(err.Error(), "engine.reference_ms must be positive") {
		t.Fatalf("missing requirement accepted: %v", err)
	}
}

func TestPoliciesForUndeclaredSiteIsDisabled(t *testing.T) {
	t.Parallel()
	var none Policies
	if none.For(SiteWebPages).Enabled {
		t.Fatal("nil policies must disable every site")
	}
}

func TestParseCatalogRejectsNonFiniteWeightAndDurationOverflow(t *testing.T) {
	t.Parallel()
	good := catalogWith("50", "100")
	cases := []struct {
		name string
		yaml string
	}{
		{"nan weight", strings.Replace(good, "weight: 0.5", "weight: .nan", 1)},
		{"pos inf weight", strings.Replace(good, "weight: 0.5", "weight: .inf", 1)},
		{"neg inf weight", strings.Replace(good, "weight: 0.5", "weight: -.inf", 1)},
		{"deadline duration overflow", catalogWith("50", "9223372036855")},
		{"reference duration overflow", catalogWith("18446744073710", "100")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseCatalog([]byte(tc.yaml)); err == nil {
				t.Fatalf("%s accepted without error", tc.name)
			}
		})
	}
}
