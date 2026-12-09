package contract

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// The candidate fixture's payloads match its manifest and hold the current
// schema. internal/db checks that the manifest's identity is current.
func TestCandidateCorpusPayloads(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	fixture := filepath.Join(root, "lycaon", "testdata", "upgrade-corpus", "candidate")
	raw, err := os.ReadFile(filepath.Join(fixture, "MANIFEST.json"))
	if errors.Is(err, fs.ErrNotExist) {
		// A published current revision has a versioned fixture instead.
		return
	}
	contractcheck.FailErr(t, "read candidate corpus manifest", err)
	var manifest struct {
		StoreSHA     string `json:"store_sha256"`
		BackupSHA    string `json:"backup_sha256"`
		SemanticsSHA string `json:"semantics_sha256"`
	}
	contractcheck.FailErr(t, "decode candidate corpus manifest", json.Unmarshal(raw, &manifest))
	for name, want := range map[string]string{
		"store.db": manifest.StoreSHA, "backup.zip": manifest.BackupSHA, "SEMANTICS.json": manifest.SemanticsSHA,
	} {
		payload, readErr := os.ReadFile(filepath.Join(fixture, name))
		contractcheck.FailErr(t, "read candidate corpus payload", readErr)
		sum := sha256.Sum256(payload)
		if hex.EncodeToString(sum[:]) != want {
			t.Fatalf("candidate corpus checksum differs: %s", name)
		}
	}
	standalone, err := os.ReadFile(filepath.Join(fixture, "store.db"))
	contractcheck.FailErr(t, "read standalone candidate database", err)
	verifyCandidateDatabase(t, standalone)
	archive, err := zip.OpenReader(filepath.Join(fixture, "backup.zip"))
	contractcheck.FailErr(t, "open candidate backup", err)
	defer func() { _ = archive.Close() }()
	archived, err := archive.Open("store.db")
	contractcheck.FailErr(t, "open archived candidate database", err)
	payload, err := io.ReadAll(archived)
	contractcheck.FailErr(t, "read archived candidate database", err)
	contractcheck.FailErr(t, "close archived candidate database", archived.Close())
	verifyCandidateDatabase(t, payload)
}

func verifyCandidateDatabase(t *testing.T, payload []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.db")
	contractcheck.FailErr(t, "write isolated candidate database", os.WriteFile(path, payload, 0o600))
	database, err := db.OpenReadOnly(t.Context(), path)
	contractcheck.FailErr(t, "open isolated candidate database", err)
	defer func() { _ = database.Close() }()
	contractcheck.FailErr(t, "verify candidate database baseline", db.CheckBaseline(t.Context(), database))
}
