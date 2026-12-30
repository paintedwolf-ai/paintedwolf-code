//go:build darwin

package osrefusal

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestDarwinFlagsAndACLInCheckCreateAndClassify(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses discretionary permissions")
	}
	base := t.TempDir()

	// Mode 0555 with an ACL allowing creation must be admitted by CheckCreateInDir.
	aclDir := filepath.Join(base, "acl-0555")
	testutil.FailErr(t, "mkdir aclDir", os.Mkdir(aclDir, 0o755))
	t.Cleanup(func() {
		_ = exec.Command("chmod", "-N", aclDir).Run()
		_ = os.Chmod(aclDir, 0o755)
	})
	testutil.FailErr(t, "chmod 0555", os.Chmod(aclDir, 0o555))
	u, err := user.Current()
	testutil.FailErr(t, "current user", err)
	testutil.FailErr(t, "chmod +a", exec.Command("chmod", "+a", u.Username+" allow add_subdirectory,add_file,search", aclDir).Run())
	if got, refused := CheckCreateInDir(aclDir); refused {
		t.Fatalf("0555 dir with allow ACL refused: %+v", got)
	}

	// UF_IMMUTABLE is user-clearable -> KindFilePermissions (never system_protection).
	immDir := filepath.Join(base, "uf-immutable")
	testutil.FailErr(t, "mkdir immDir", os.Mkdir(immDir, 0o755))
	t.Cleanup(func() { _ = unix.Chflags(immDir, 0) })
	testutil.FailErr(t, "chflags UF_IMMUTABLE", unix.Chflags(immDir, unix.UF_IMMUTABLE))
	got, ok := Classify(syscall.EPERM, immDir)
	if !ok || got.Kind != KindFilePermissions {
		t.Fatalf("Classify(EPERM, UF_IMMUTABLE) = (%+v, %v), want KindFilePermissions", got, ok)
	}
	gotCreate, refused := CheckCreateInDir(immDir)
	if !refused || gotCreate.Kind != KindFilePermissions {
		t.Fatalf("CheckCreateInDir(UF_IMMUTABLE) = (%+v, %v), want KindFilePermissions", gotCreate, refused)
	}

	// UF_APPEND gives EPERM on overwrite/truncate and is not privacy protection -> KindSystemRefused.
	appFile := filepath.Join(base, "uappnd.txt")
	testutil.FailErr(t, "write appFile", os.WriteFile(appFile, []byte("x"), 0o600))
	t.Cleanup(func() { _ = unix.Chflags(appFile, 0) })
	testutil.FailErr(t, "chflags UF_APPEND", unix.Chflags(appFile, unix.UF_APPEND))
	gotApp, ok := Classify(syscall.EPERM, appFile)
	if !ok || gotApp.Kind != KindSystemRefused {
		t.Fatalf("Classify(EPERM, UF_APPEND) = (%+v, %v), want KindSystemRefused", gotApp, ok)
	}
}
