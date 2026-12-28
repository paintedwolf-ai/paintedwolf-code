package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

var (
	errArchiveDuplicateEntry   = errors.New("duplicate SHA256SUMS entry")
	errArchiveMissingFile      = errors.New("missing file listed in SHA256SUMS")
	errArchiveChecksumMismatch = errors.New("archive checksum mismatch")
	errArchiveUnrecordedFile   = errors.New("unrecorded file in archive")
)

// TestWorkflowArchiveChecksums verifies that every sealed copy under archive/<workflow>/<version>/
// is intact, byte-identical to its recorded SHA256SUMS, and has no untracked files.
func TestWorkflowArchiveChecksums(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	packsRoot := filepath.Join(root, "lycaon", "config", "packs")

	var archiveDirs []string
	err := filepath.WalkDir(packsRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && filepath.Base(filepath.Dir(filepath.Dir(path))) == "archive" {
			archiveDirs = append(archiveDirs, path)
			return filepath.SkipDir
		}
		return nil
	})
	contractcheck.FailErr(t, "walking packs for archive directories", err)

	if len(archiveDirs) == 0 {
		t.Fatalf("expected at least one archive directory under %s", packsRoot)
	}

	for _, archiveDir := range archiveDirs {
		t.Run(archiveDir, func(t *testing.T) {
			t.Parallel()
			contractcheck.FailErr(t, "verify workflow archive", verifyWorkflowArchiveDir(archiveDir))
		})
	}
}

func verifyWorkflowArchiveDir(archiveDir string) error {
	sumsPath := filepath.Join(archiveDir, "SHA256SUMS")
	sumsBytes, err := os.ReadFile(sumsPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", sumsPath, err)
	}

	lines := strings.Split(strings.TrimSpace(string(sumsBytes)), "\n")
	expectedSums := make(map[string]string)
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return fmt.Errorf("malformed SHA256SUMS line in %s: %q", sumsPath, line)
		}
		relPath := filepath.ToSlash(filepath.Clean(fields[1]))
		if _, dup := expectedSums[relPath]; dup {
			return fmt.Errorf("%w: %q in %s", errArchiveDuplicateEntry, relPath, sumsPath)
		}
		expectedSums[relPath] = fields[0]
	}

	if len(expectedSums) == 0 {
		return fmt.Errorf("%s has no checksum entries", sumsPath)
	}

	var errs []error
	// Verify each file listed in SHA256SUMS matches.
	for relPath, expectedHex := range expectedSums {
		fullPath := filepath.Join(archiveDir, filepath.FromSlash(relPath))
		data, err := os.ReadFile(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("%w: %s", errArchiveMissingFile, relPath))
				continue
			}
			return fmt.Errorf("reading file %s listed in SHA256SUMS: %w", fullPath, err)
		}
		sum := sha256.Sum256(data)
		actualHex := hex.EncodeToString(sum[:])
		if actualHex != expectedHex {
			errs = append(errs, fmt.Errorf("%w: %s got %s, want %s", errArchiveChecksumMismatch, relPath, actualHex, expectedHex))
		}
	}

	// Verify no extra files exist in archiveDir.
	err = filepath.WalkDir(archiveDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(archiveDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "SHA256SUMS" || strings.HasPrefix(filepath.Base(path), ".") {
			return nil
		}
		if _, ok := expectedSums[rel]; !ok {
			errs = append(errs, fmt.Errorf("%w: %s in %s", errArchiveUnrecordedFile, rel, archiveDir))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("walking %s: %w", archiveDir, err)
	}
	return errors.Join(errs...)
}

func TestVerifyWorkflowArchiveDirRejectsDuplicatesAndChecksBothDirections(t *testing.T) {
	t.Parallel()
	hashOf := func(body string) string {
		sum := sha256.Sum256([]byte(body))
		return hex.EncodeToString(sum[:])
	}
	writeArchive := func(t *testing.T, dir string, files map[string]string, sums string) {
		t.Helper()
		contractcheck.FailErr(t, "create archive dir", os.MkdirAll(dir, 0o755))
		for rel, body := range files {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			contractcheck.FailErr(t, "create parent dir for "+rel, os.MkdirAll(filepath.Dir(full), 0o755))
			contractcheck.FailErr(t, "write "+rel, os.WriteFile(full, []byte(body), 0o600))
		}
		contractcheck.FailErr(t, "write SHA256SUMS", os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums), 0o600))
	}

	const identicalBody = "id: sample\nversion: 1.0.0\n"
	identicalHex := hashOf(identicalBody)

	t.Run("rejects duplicate path rows", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			sums string
		}{
			{
				name: "exact duplicate",
				sums: identicalHex + "  workflow.yaml\n" + identicalHex + "  workflow.yaml\n",
			},
			{
				name: "normalized duplicate",
				sums: identicalHex + "  workflow.yaml\n" + identicalHex + "  ./workflow.yaml\n",
			},
			{
				name: "duplicate with stale first digest",
				sums: strings.Repeat("0", 64) + "  workflow.yaml\n" + identicalHex + "  workflow.yaml\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := filepath.Join(t.TempDir(), "archive", "sample", "1.0.0")
				writeArchive(t, dir, map[string]string{"workflow.yaml": identicalBody}, tc.sums)
				err := verifyWorkflowArchiveDir(dir)
				if !errors.Is(err, errArchiveDuplicateEntry) {
					t.Fatalf("%s: verifyWorkflowArchiveDir err = %v, want %v", tc.name, err, errArchiveDuplicateEntry)
				}
			})
		}
	})

	t.Run("accepts distinct names with identical contents", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "archive", "sample", "1.0.0")
		sums := identicalHex + "  a.yaml\n" + identicalHex + "  b.yaml\n"
		writeArchive(t, dir, map[string]string{
			"a.yaml": identicalBody,
			"b.yaml": identicalBody,
		}, sums)
		contractcheck.FailErr(t, "verify distinct names with identical contents", verifyWorkflowArchiveDir(dir))
	})

	t.Run("accepts same filename across distinct archive versions", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		v1 := filepath.Join(root, "archive", "sample", "1.0.0")
		v2 := filepath.Join(root, "archive", "sample", "2.0.0")
		v2Body := "id: sample\nversion: 2.0.0\n"
		writeArchive(t, v1, map[string]string{"workflow.yaml": identicalBody}, identicalHex+"  workflow.yaml\n")
		writeArchive(t, v2, map[string]string{"workflow.yaml": v2Body}, hashOf(v2Body)+"  workflow.yaml\n")
		contractcheck.FailErr(t, "verify archive v1", verifyWorkflowArchiveDir(v1))
		contractcheck.FailErr(t, "verify archive v2", verifyWorkflowArchiveDir(v2))
	})

	t.Run("enforces both directions against paired valid control", func(t *testing.T) {
		t.Parallel()
		validDir := filepath.Join(t.TempDir(), "archive", "sample", "1.0.0")
		writeArchive(t, validDir, map[string]string{"workflow.yaml": identicalBody}, identicalHex+"  workflow.yaml\n")
		contractcheck.FailErr(t, "paired valid control", verifyWorkflowArchiveDir(validDir))

		mismatchDir := filepath.Join(t.TempDir(), "archive", "sample", "1.0.0")
		writeArchive(t, mismatchDir, map[string]string{"workflow.yaml": "tampered\n"}, identicalHex+"  workflow.yaml\n")
		if err := verifyWorkflowArchiveDir(mismatchDir); !errors.Is(err, errArchiveChecksumMismatch) {
			t.Fatalf("checksum mismatch err = %v, want %v", err, errArchiveChecksumMismatch)
		}

		missingDir := filepath.Join(t.TempDir(), "archive", "sample", "1.0.0")
		writeArchive(t, missingDir, map[string]string{"workflow.yaml": identicalBody}, identicalHex+"  workflow.yaml\n"+identicalHex+"  missing.yaml\n")
		if err := verifyWorkflowArchiveDir(missingDir); !errors.Is(err, errArchiveMissingFile) {
			t.Fatalf("missing listed file err = %v, want %v", err, errArchiveMissingFile)
		}

		extraDir := filepath.Join(t.TempDir(), "archive", "sample", "1.0.0")
		writeArchive(t, extraDir, map[string]string{
			"workflow.yaml": identicalBody,
			"untracked.txt": "extra\n",
		}, identicalHex+"  workflow.yaml\n")
		if err := verifyWorkflowArchiveDir(extraDir); !errors.Is(err, errArchiveUnrecordedFile) {
			t.Fatalf("untracked file err = %v, want %v", err, errArchiveUnrecordedFile)
		}
	})
}
