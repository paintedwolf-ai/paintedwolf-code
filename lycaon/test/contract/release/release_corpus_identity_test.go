package contract

import (
	"archive/zip"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/db/migrations"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestReleaseCandidateCorpusIdentity(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	version := strings.TrimSpace(contractcheck.ReadRepoFile(t, root, "VERSION"))
	cmd := exec.CommandContext(t.Context(), "python3", filepath.Join(root, "scripts/upgrade-fixture-files.py"), "source-static",
		"--inventory-root", filepath.Join(root, "lycaon/testdata/upgrade-corpus"), "--version", version,
		"--schema-lock", filepath.Join(root, "lycaon/internal/db/schema_version_lock.json"))
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	contractcheck.FailErr(t, "validate source corpus identity and integrity", err)
	var selected struct {
		Fixture string              `json:"fixture"`
		Schema  migrations.Baseline `json:"schema_identity"`
	}
	contractcheck.FailErr(t, "read source fixture", json.Unmarshal(out, &selected))
	current, err := db.CurrentBaseline(t.Context())
	contractcheck.FailErr(t, "read current schema baseline", err)
	if selected.Schema != current {
		t.Fatalf("%s claims schema %+v, want %+v", selected.Fixture, selected.Schema, current)
	}
	fixture := selected.Fixture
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
