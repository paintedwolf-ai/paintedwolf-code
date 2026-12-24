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

// Resources specifies the complete permitted delta from the bundled pack.
// The installed candidate test verifies the external harness against it.
func Resources(t *testing.T, owner string, tables bool) map[config.Rel]string {
	t.Helper()
	files := map[config.Rel]string{}
	if tables {
		files[config.Platform.Join("host", "next-steps", "COMMAND_DATABASE_STOPPED.yaml")] = Fixture(t, "tables.yaml")
	}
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
		files[entry] = body
		files[dir.Join(Reference)] = Fixture(t, "callers.md")
	}
	return files
}

// Stage keeps isolated routing and Cartesian tests in memory.
func Stage(t *testing.T, owner string) *extpacks.EffectiveCatalog {
	t.Helper()
	if files := Resources(t, owner, false); len(files) > 0 {
		configtest.Overlay(t, files)
	}
	catalog, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "inventory study pack", err)
	return catalog
}
