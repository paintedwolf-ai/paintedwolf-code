package oar

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// LoadEngineDeclaration reads and validates a declaration file in package oar tests.
func LoadEngineDeclaration(path string) (*EngineDeclaration, error) {
	raw, err := os.ReadFile(path) // #nosec G304 — test fixture path.
	if err != nil {
		return nil, fmt.Errorf("oar engine declaration: read %s: %w", path, err)
	}
	return ParseEngineDeclaration(raw)
}

// ensureCatalog installs the bundled anchor catalog for LoadDir tests.
// Does not Clear — other tests in the package may share process catalog state.
func ensureCatalog(t *testing.T) {
	t.Helper()
	path := filepath.Join(testutil.CheckoutRoot(t), "lycaon", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")
	testutil.FailErr(t, "install catalog", anchorcatalog.InstallFile(path))
	// A core anchor only resolves through the host's capability document
	// ([OAR-PROF-3]), so a test that loads rules needs it installed too.
	profile := filepath.Join(testutil.CheckoutRoot(t), "lycaon", "config", "packs", "painted-wolf",
		"platform", "host", "anchors", "oar-profile.yaml")
	declaration, err := loadEngineDeclaration(profile)
	testutil.FailErr(t, "load capability document", err)
	testutil.FailErr(t, "install capability document", InstallEngineDeclaration(declaration))
}

func loadEngineDeclaration(path string) (*EngineDeclaration, error) {
	raw, err := os.ReadFile(path) // #nosec G304 — test fixture path supplied by the caller.
	if err != nil {
		return nil, fmt.Errorf("oar engine declaration: read %s: %w", path, err)
	}
	return ParseEngineDeclaration(raw)
}

// installTestDeclaration swaps installedDeclaration for partial fixture unit tests
// inside package oar and restores the previous declaration on cleanup.
func installTestDeclaration(t *testing.T, d *EngineDeclaration) {
	t.Helper()
	prev := installedDeclaration.Load()
	if d != nil {
		d.attachBindingCache()
	}
	installedDeclaration.Store(d)
	t.Cleanup(func() { installedDeclaration.Store(prev) })
}
