package denialprobe

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCreateAndRemoveWithDistinguishesStagesAndChecksResidue(t *testing.T) {
	t.Run("missing parent fails at open stage", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing", ".pw-confinement-probe")
		stage, err := createAndRemoveWith(path, os.Remove, os.Lstat)
		if stage != StageOpen || !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("missing parent = (%q, %v), want (%q, ENOENT)", stage, err, StageOpen)
		}
	})

	t.Run("existing probe preserves exclusive create at open stage", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".pw-confinement-probe")
		testutil.FailErr(t, "seed existing", os.WriteFile(path, []byte("x"), 0o600))
		stage, err := createAndRemoveWith(path, os.Remove, os.Lstat)
		if stage != StageOpen || !errors.Is(err, syscall.EEXIST) {
			t.Fatalf("existing file = (%q, %v), want (%q, EEXIST)", stage, err, StageOpen)
		}
	})

	t.Run("remove ENOENT succeeds only when Lstat confirms no residue", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".pw-confinement-probe")
		stage, err := createAndRemoveWith(path, func(p string) error {
			// Simulate the performer already removing the probe file before a
			// restarted unlinkat returns ENOENT.
			if err := os.Remove(p); err != nil {
				return err
			}
			return &os.PathError{Op: "remove", Path: p, Err: syscall.ENOENT}
		}, os.Lstat)
		if stage != "" || err != nil {
			t.Fatalf("already-removed probe = (%q, %v), want (\"\", nil)", stage, err)
		}
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Fatalf("probe left residue: %v", statErr)
		}
	})

	t.Run("remove ENOENT fails at remove stage if residue remains", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".pw-confinement-probe")
		stage, err := createAndRemoveWith(path, func(p string) error {
			return &os.PathError{Op: "remove", Path: p, Err: syscall.ENOENT}
		}, os.Lstat)
		if stage != StageRemove || !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("residue with ENOENT = (%q, %v), want (%q, ENOENT)", stage, err, StageRemove)
		}
		if _, statErr := os.Lstat(path); statErr != nil {
			t.Fatalf("expected residue to exist during test: %v", statErr)
		}
		_ = os.Remove(path)
	})

	t.Run("remove non-ENOENT fails at remove stage", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".pw-confinement-probe")
		stage, err := createAndRemoveWith(path, func(p string) error {
			return &os.PathError{Op: "remove", Path: p, Err: syscall.EACCES}
		}, os.Lstat)
		if stage != StageRemove || !errors.Is(err, syscall.EACCES) {
			t.Fatalf("remove EACCES = (%q, %v), want (%q, EACCES)", stage, err, StageRemove)
		}
		_ = os.Remove(path)
	})

	t.Run("post-open failures never count as boundary denials", func(t *testing.T) {
		for _, stage := range []string{StageWrite, StageClose, StageRemove} {
			res := Result{Step: Step{Kind: CreateFile, Path: "/p"}, Errno: int(syscall.ENOENT), Stage: stage}
			if res.Denied() {
				t.Fatalf("stage %q with ENOENT wrongly counted as Denied", stage)
			}
		}
		openDenied := Result{Step: Step{Kind: CreateFile, Path: "/p"}, Errno: int(syscall.ENOENT), Stage: StageOpen}
		if !openDenied.Denied() {
			t.Fatal("open stage ENOENT should count as Denied")
		}
	})
}
