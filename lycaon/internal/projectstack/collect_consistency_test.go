package projectstack

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCollectUsesSingleManifestSnapshotForDepsAndFingerprint(t *testing.T) {
	root := t.TempDir()
	goMod := []byte("module example.com/demo\n\ngo 1.24\n\nrequire github.com/alpha/pkg v1.0.0\n")
	testutil.FailErr(t, "write go.mod", os.WriteFile(filepath.Join(root, "go.mod"), goMod, 0o600))

	got, err := Collect(t.Context(), root, nil)
	testutil.FailErr(t, "Collect", err)

	if len(got.Deps) != 1 || got.Deps[0].Name != "github.com/alpha/pkg" {
		t.Fatalf("Deps = %+v, want [github.com/alpha/pkg]", got.Deps)
	}

	// Verify fingerprint matches the exact snapshot bytes parsed into Deps.
	h := sha256.New()
	h.Write([]byte("go.mod"))
	h.Write(goMod)
	wantFP := hex.EncodeToString(h.Sum(nil))[:32]
	if got.Fingerprint != wantFP {
		t.Fatalf("Fingerprint = %q, want %q", got.Fingerprint, wantFP)
	}

	// Direct snapshot consistency: changing disk after snapshot creation cannot
	// cause deps and fingerprint computed from the snapshot to diverge.
	snaps := readManifestSnapshots(root, []string{"go.mod"})
	testutil.FailErr(t, "mutate go.mod on disk", os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/demo\n\nrequire github.com/beta/other v2.0.0\n"), 0o600))

	deps := depsFromManifestSnapshots(snaps)
	fp := fingerprint(root, nil, snaps, nil)
	if len(deps) != 1 || deps[0].Name != "github.com/alpha/pkg" {
		t.Fatalf("snapshot deps = %+v, want alpha", deps)
	}
	if fp != wantFP {
		t.Fatalf("snapshot fingerprint = %q, want %q (must use snapshot bytes, not re-read disk)", fp, wantFP)
	}
}
