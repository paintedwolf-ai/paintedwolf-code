package credentialstore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDevelopmentIdentityDistinguishesLossFromCorruption(t *testing.T) {
	vault := filepath.Join(t.TempDir(), VaultBasename)
	provider := newDevelopmentIdentityProvider(vault)
	if _, err := provider.LoadOrCreate(true); !errors.Is(err, ErrIdentityMissing) {
		t.Fatalf("absent identity with existing vault: %v", err)
	}
	path := developmentIdentityPath(vault)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing identity was replaced: %v", err)
	}
	if err := os.WriteFile(path, []byte("malformed fixture"), 0600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if _, err := provider.LoadOrCreate(true); !errors.Is(err, ErrVaultCorrupt) {
		t.Fatalf("malformed identity with existing vault: %v", err)
	}
}
