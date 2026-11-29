package wiring

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	sampleCrashStoreTemplateEnv = "PW_TE02_RECORD_STORE_TEMPLATE"
	sampleCrashStoreTemplate    = "empty-store-template.db"
)

func recordCrashStoreTemplate(t *testing.T, dir, killAt string) {
	t.Helper()
	if killAt == "" && os.Getenv(sampleCrashStoreTemplateEnv) == "1" {
		cloneDatabaseBaseline(t, filepath.Join(dir, sampleCrashStoreTemplate))
	}
}

func TestTE02PrivateCrashStoreCopies(t *testing.T) {
	t.Setenv(sampleCrashStoreTemplateEnv, "1")
	referenceDir := t.TempDir()
	sampleCrashChildBuilds(t, referenceDir, "turn", "", finishedExit)
	points := readCommitPoints(t, referenceDir)
	requirePinnedCommitPoints(t, points)
	reference := readCrashRun(t, referenceDir, sampleCrashChildBuilds(t, referenceDir, "boot", "", 0))
	checkCrashRun(t, reference, reference)

	template := filepath.Join(referenceDir, sampleCrashStoreTemplate)
	image, err := os.ReadFile(template)
	testutil.FailErr(t, "read empty store template", err)
	dirs := []string{t.TempDir(), t.TempDir()}
	for _, dir := range dirs {
		testutil.FailErr(t, "write private store template", os.WriteFile(filepath.Join(dir, crashStore), image, 0o600))
	}

	middle := points[len(points)/2]
	for index, dir := range dirs {
		caseStore := filepath.Join(dir, crashStore)
		requireCrashStoreBytes(t, caseStore, image)
		killed := sampleCrashChildBuilds(t, dir, "turn", middle, crashExit)
		if sessions := len(rowsOf(t, dumpStore(t, caseStore), "sessions")); sessions != 1 {
			t.Fatalf("private store %d has %d seeded sessions, want one", index+1, sessions)
		}
		if index == 0 {
			requireCrashStoreBytes(t, filepath.Join(dirs[1], crashStore), image)
		}
		boot := sampleCrashChildBuilds(t, dir, "boot", "", 0)
		checkCrashRun(t, readCrashRun(t, dir, boot), reference)
		logCrashCell(t, killed, boot)
	}
	requireCrashStoreBytes(t, template, image)
	t.Logf("TE02 two isolated store copies, template bytes %d, SHA-256 %x", len(image), sha256.Sum256(image))
}

func requireCrashStoreBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	testutil.FailErr(t, "read private store bytes", err)
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs from the original store template", filepath.Base(path))
	}
}
