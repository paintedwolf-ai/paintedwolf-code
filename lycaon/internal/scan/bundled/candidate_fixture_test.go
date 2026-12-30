package bundled_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/scan/bundled"
	"github.com/lycaon/lycaon/internal/testutil"
)

type candidateFixture struct {
	directory  string
	binary     string
	payload    []byte
	provenance map[string]any
	lock       map[string]any
}

func newCandidateFixture(t *testing.T) candidateFixture {
	t.Helper()
	root := t.TempDir()
	architecture := runtime.GOARCH
	if architecture == "amd64" {
		architecture = "x86_64"
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" {
		architecture = "aarch64"
	}
	f := candidateFixture{
		directory: root, binary: bundled.BinaryPath(root), payload: []byte("candidate executable bytes"),
		lock: map[string]any{"revision": strings.Repeat("a", 40), "upstream_version": "1.29.0", "patch_version": 26},
		provenance: map[string]any{
			"schema_version": 1, "upstream_revision": strings.Repeat("a", 40),
			"platform": runtime.GOOS, "architecture": architecture, "version": "1.29.0+paintedwolf.26",
		},
	}
	testutil.FailErr(t, "write candidate executable", os.WriteFile(f.binary, f.payload, 0o755))
	f.provenance["binary_sha256"] = fixtureDigest(f.payload)
	f.provenance["binary_bytes"] = len(f.payload)
	lock := fixtureJSON(t, f.lock)
	f.provenance["source_lock_sha256"] = fixtureDigest(lock)
	testutil.FailErr(t, "write source lock", os.WriteFile(filepath.Join(root, "source-lock.json"), lock, 0o600))
	f.writeProvenance(t)
	return f
}

func fixtureDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func fixtureJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	testutil.FailErr(t, "encode candidate metadata", err)
	return raw
}

func (f candidateFixture) writeProvenance(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "write candidate provenance", os.WriteFile(filepath.Join(f.directory, "provenance.json"), fixtureJSON(t, f.provenance), 0o600))
}
