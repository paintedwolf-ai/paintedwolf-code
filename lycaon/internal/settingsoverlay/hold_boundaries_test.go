package settingsoverlay

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEnsureCurrentFormatBoundaries(t *testing.T) {
	// Negative: empty root refused with ErrFormatInvalid.
	if err := EnsureCurrentFormat("   "); !errors.Is(err, ErrFormatInvalid) {
		t.Fatalf("EnsureCurrentFormat(empty) err = %v, want ErrFormatInvalid", err)
	}

	// Negative: newer overlay_format version refused with ErrFormatTooNew.
	tooNewRoot := t.TempDir()
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(filepath.Dir(FormatPath(tooNewRoot)), 0o755))
	testutil.FailErr(t, "write future format", os.WriteFile(FormatPath(tooNewRoot), []byte(fmt.Sprintf("overlay_format: %d\n", MaxFormat+1)), 0o644))
	if err := EnsureCurrentFormat(tooNewRoot); !errors.Is(err, ErrFormatTooNew) {
		t.Fatalf("EnsureCurrentFormat(too new) err = %v, want ErrFormatTooNew", err)
	}

	// Positive: writes current overlay_format marker and passes CheckFormat.
	freshRoot := t.TempDir()
	testutil.FailErr(t, "EnsureCurrentFormat fresh", EnsureCurrentFormat(freshRoot))
	testutil.FailErr(t, "CheckFormat fresh", CheckFormat(freshRoot))
}

func TestIsRecoveryOnlyDirBoundary(t *testing.T) {
	base := t.TempDir()

	// Negative: directory not named DirName() (.paintedwolf) returns false even if it only holds recovery/.
	wrongName := filepath.Join(base, "not-overlay")
	testutil.FailErr(t, "mkdir wrongName/recovery", os.MkdirAll(filepath.Join(wrongName, RecoveryDirName), 0o755))
	if IsRecoveryOnlyDir(wrongName) {
		t.Fatal("IsRecoveryOnlyDir returned true for non-overlay directory name")
	}

	// Positive: .paintedwolf containing only recovery/ returns true.
	overlayDir := filepath.Join(base, DirName())
	testutil.FailErr(t, "mkdir .paintedwolf/recovery", os.MkdirAll(filepath.Join(overlayDir, RecoveryDirName), 0o755))
	if !IsRecoveryOnlyDir(overlayDir) {
		t.Fatal("IsRecoveryOnlyDir returned false for recovery-only .paintedwolf dir")
	}

	// Negative: adding a second entry causes IsRecoveryOnlyDir to return false.
	testutil.FailErr(t, "write extra file", os.WriteFile(filepath.Join(overlayDir, "config.yaml"), []byte("x: 1\n"), 0o644))
	if IsRecoveryOnlyDir(overlayDir) {
		t.Fatal("IsRecoveryOnlyDir returned true when extra entry exists")
	}
}
