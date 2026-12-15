// Package relationships stages skill comparison fixtures in a test's
// bundled source. It does not register a procedure in the installed pack.
package relationships

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	Trace     = "trace-a-system-invariant"
	Dedicated = "investigate-code-relationships"
	Reference = "references/callers.md"
)

func Fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "lycaon", "internal", "testsetup", "relationships", "testdata", name))
	testutil.FailErr(t, "load skill fixture", err)
	return string(data)
}

// Stage mutually exclusive stock-catalog candidates using the same reference
// bytes. No production extension or user skill participates in this study.
func Stage(t *testing.T, owner string) *extpacks.EffectiveCatalog {
	t.Helper()
	if owner != "" {
		dir := config.Platform.Join("skills", owner)
		entry := dir.Join("SKILL.md")
		var body string
		switch owner {
		case Trace:
			base, err := config.Read(entry)
			testutil.FailErr(t, "read trace procedure", err)
			body = string(base) + Fixture(t, "pointer.md")
		case Dedicated:
			body = Fixture(t, "SKILL.md")
		default:
			t.Fatalf("unknown owner %q", owner)
		}
		configtest.Overlay(t, map[config.Rel]string{entry: body, dir.Join(Reference): Fixture(t, "callers.md")})
	}
	packs, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "inventory study pack", err)
	return extpacks.Resolve(t.Context(), extpacks.ResolveInput{Packs: packs, Desired: extpacks.EmptyDesired()})
}
