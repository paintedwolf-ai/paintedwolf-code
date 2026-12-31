package desktoptrash

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMoveValidatesAbsolutePath(t *testing.T) {
	ctx := context.Background()
	if _, err := Move(ctx, "relative/path"); err == nil {
		t.Fatal("expected error for relative path, got nil")
	}
	if _, err := Move(ctx, "/path/with\x00null"); err == nil {
		t.Fatal("expected error for path with null character, got nil")
	}
}

func TestMoveFileToTrash(t *testing.T) {
	tmpDir := t.TempDir()
	filePath := filepath.Join(tmpDir, "test_file.txt")
	if err := os.WriteFile(filePath, []byte("test content"), 0o600); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	ctx := context.Background()
	receipt, err := Move(ctx, filePath)
	if err != nil {
		t.Fatalf("Move failed: %v", err)
	}

	if _, err := os.Lstat(filePath); !os.IsNotExist(err) {
		t.Fatalf("expected file to be moved to trash, but it still exists: %v", err)
	}
	if err := RestoreWith(ctx, receipt, fseffect.Location{Root: tmpDir, Rel: filepath.Base(filePath)}, nil); err != nil {
		t.Fatalf("restore native receipt: %v", err)
	}
}

func TestMoveDirectoryToTrash(t *testing.T) {
	tmpDir := t.TempDir()
	subDir := filepath.Join(tmpDir, "test_dir")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatalf("failed to create test directory: %v", err)
	}
	subFile := filepath.Join(subDir, "inner.txt")
	if err := os.WriteFile(subFile, []byte("inner"), 0o600); err != nil {
		t.Fatalf("failed to create inner file: %v", err)
	}

	ctx := context.Background()
	receipt, err := Move(ctx, subDir)
	if err != nil {
		t.Fatalf("Move failed on directory: %v", err)
	}

	if _, err := os.Lstat(subDir); !os.IsNotExist(err) {
		t.Fatalf("expected directory to be moved to trash, but it still exists: %v", err)
	}
	if err := RestoreWith(ctx, receipt, fseffect.Location{Root: tmpDir, Rel: filepath.Base(subDir)}, nil); err != nil {
		t.Fatalf("restore native directory receipt: %v", err)
	}
}

func TestRestoreRefusesUnknownReceiptVersion(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "recorded")
	testutil.FailErr(t, "write retained receipt fixture", os.WriteFile(path, []byte("preserved"), 0600))
	err := RestoreWith(t.Context(), Receipt{FormatVersion: 999, Platform: runtime.GOOS, Path: path, Identity: "unknown"}, fseffect.Location{Root: root, Rel: "destination"}, nil)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unknown receipt = %v", err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "preserved" {
		t.Fatalf("recorded item changed: %q %v", body, err)
	}
}

func TestRestoreIgnoresOnlyTheDeviceInItsReceipt(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "entry")
	if err := os.WriteFile(entry, []byte("kept"), 0o600); err != nil {
		t.Fatal("seed entry: ", err)
	}
	identity, err := fspath.EntryIdentity(entry)
	if err != nil {
		t.Fatal("identify entry: ", err)
	}
	receipt := Receipt{FormatVersion: 1, Platform: runtime.GOOS, Path: entry, Identity: "9:1:1:1"}
	destination := fseffect.Location{Root: dir, Rel: "restored"}
	if err := RestoreWith(t.Context(), receipt, destination, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("restore of another entry = %v", err)
	}
	receipt.Identity = "9" + identity
	if err := RestoreWith(t.Context(), receipt, destination, nil); err != nil {
		t.Fatalf("restore after a device change: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "restored")); err != nil || string(raw) != "kept" {
		t.Fatalf("restored = %q, %v", raw, err)
	}
}

func TestReceiptValidForHost(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "entry")
	valid := NewReceipt(abs, "id-1")
	if !valid.ValidForHost() {
		t.Fatalf("NewReceipt(%q, %q) not valid for host: %+v", abs, "id-1", valid)
	}
	invalid := []Receipt{
		{FormatVersion: 2, Platform: runtime.GOOS, Path: abs, Identity: "id-1"},
		{FormatVersion: 1, Platform: "other-os", Path: abs, Identity: "id-1"},
		{FormatVersion: 1, Platform: runtime.GOOS, Path: "relative/path", Identity: "id-1"},
		{FormatVersion: 1, Platform: runtime.GOOS, Path: abs, Identity: ""},
	}
	for _, r := range invalid {
		if r.ValidForHost() {
			t.Errorf("expected invalid receipt %+v", r)
		}
	}
}

func TestRecoveryAreaKeepsSelectionAndExistingDestination(t *testing.T) {
	for _, taken := range []bool{false, true} {
		t.Run(map[bool]string{true: "occupied", false: "empty"}[taken], func(t *testing.T) {
			root, area := t.TempDir(), t.TempDir()
			path, slot := filepath.Join(root, "selected"), filepath.Join(area, "slot")
			testutil.FailErr(t, "seed original", os.WriteFile(path, []byte("before"), 0600))
			expected, err := fspath.EntryIdentity(path)
			testutil.FailErr(t, "identify original", err)
			dest := RecoveryArea(fseffect.Location{Root: root, Rel: "selected"}, expected, area, "slot", nil)
			if taken {
				testutil.FailErr(t, "use slot", os.WriteFile(slot, []byte("other"), 0600))
			} else {
				testutil.FailErr(t, "set original aside", os.Rename(path, path+".saved"))
				testutil.FailErr(t, "replace original", os.WriteFile(path, []byte("new"), 0600))
			}
			receipt, err := MoveTo(t.Context(), path, dest)
			if err == nil || receipt != (Receipt{}) {
				t.Fatalf("refused move got receipt %+v, err %v", receipt, err)
			}
			if taken {
				got, readErr := os.ReadFile(slot)
				testutil.FailErr(t, "read occupied slot", readErr)
				if string(got) != "other" {
					t.Fatal("replaced existing slot")
				}
			} else if _, err := os.Lstat(slot); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected recovery entry: %v", err)
			}
			got, err := os.ReadFile(path)
			testutil.FailErr(t, "inspect source", err)
			if taken && string(got) != "before" || !taken && string(got) != "new" {
				t.Fatalf("source changed: %q", got)
			}
		})
	}
}
