package osrefusal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestClassifyDistinguishesErrnoFacts(t *testing.T) {
	dir := t.TempDir()
	wantEPERM := KindSystemRefused
	if runtime.GOOS == "darwin" {
		wantEPERM = KindOSPrivacy
	}
	for _, tc := range []struct {
		name      string
		err       error
		path      string
		wantKind  Kind
		wantErrno syscall.Errno
		wantOK    bool
	}{
		{"nil", nil, dir, KindNone, 0, false},
		{"not exist", os.ErrNotExist, dir, KindNone, 0, false},
		{"erofs", fmt.Errorf("mkdir: %w", syscall.EROFS), dir, KindSystemProtection, syscall.EROFS, true},
		{"eacces", fmt.Errorf("open: %w", syscall.EACCES), dir, KindFilePermissions, syscall.EACCES, true},
		{"eperm with path", fmt.Errorf("open: %w", syscall.EPERM), dir, wantEPERM, syscall.EPERM, true},
		{"eperm without path", fmt.Errorf("open: %w", syscall.EPERM), "", KindSystemRefused, syscall.EPERM, true},
		{"generic permission", fs.ErrPermission, dir, KindSystemRefused, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Classify(tc.err, tc.path)
			if ok != tc.wantOK || got.Kind != tc.wantKind || got.Errno != tc.wantErrno {
				t.Fatalf("Classify(%v, %q) = (%+v, %v), want (Kind=%q Errno=%v, %v)", tc.err, tc.path, got, ok, tc.wantKind, tc.wantErrno, tc.wantOK)
			}
		})
	}
}

func TestCheckCreateInDirChecksPermissionsWithoutOpening(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses discretionary directory mode bits")
	}
	base := t.TempDir()
	writable := filepath.Join(base, "writable")
	traversable := filepath.Join(base, "traversable")
	readonly := filepath.Join(base, "readonly")
	for _, d := range []string{writable, traversable, readonly} {
		testutil.FailErr(t, "mkdir "+d, os.Mkdir(d, 0o755))
		t.Cleanup(func() { _ = os.Chmod(d, 0o755) })
	}
	testutil.FailErr(t, "chmod traversable 0311", os.Chmod(traversable, 0o311))
	testutil.FailErr(t, "chmod readonly 0555", os.Chmod(readonly, 0o555))

	if got, refused := CheckCreateInDir(writable); refused {
		t.Fatalf("writable dir refused: %+v", got)
	}
	if got, refused := CheckCreateInDir(traversable); refused {
		t.Fatalf("0311 traversable+writable dir refused: %+v", got)
	}
	got, refused := CheckCreateInDir(readonly)
	if !refused || got.Kind != KindFilePermissions || got.Errno != syscall.EACCES {
		t.Fatalf("0555 readonly dir = (%+v, %v), want KindFilePermissions/EACCES", got, refused)
	}

	wrapped := &Error{Refusal: got, Err: syscall.EACCES}
	if !errors.Is(wrapped, ErrRefused) || !errors.Is(wrapped, syscall.EACCES) {
		t.Fatalf("Error wrapper lost ErrRefused or EACCES: %v", wrapped)
	}
}
