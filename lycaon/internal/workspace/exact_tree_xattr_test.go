//go:build darwin || linux

package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

func requireXattrDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	probe := filepath.Join(dir, ".xattr-probe")
	testutil.FailErr(t, "create xattr probe", os.WriteFile(probe, nil, 0o600))
	if err := unix.Lsetxattr(probe, "user.pw_probe", []byte("ok"), 0); err != nil {
		if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
			t.Skipf("filesystem does not support user xattrs: %v", err)
		}
		t.Fatalf("set probe xattr: %v", err)
	}
	_ = os.Remove(probe)
	return dir
}

func getXattr(t *testing.T, path, name string) []byte {
	t.Helper()
	sz, err := unix.Lgetxattr(path, name, nil)
	if err != nil {
		t.Fatalf("get xattr %q on %q: %v", name, path, err)
	}
	buf := make([]byte, sz)
	n, err := unix.Lgetxattr(path, name, buf)
	if err != nil {
		t.Fatalf("read xattr %q on %q: %v", name, path, err)
	}
	return buf[:n]
}

// N531: PlanTreeExact, CopyTreeExact, and TreeSHA256 must plan, copy, and
// compare extended attributes on files, subdirectories, and the root folder.
func TestCopyTreeExactPreservesExtendedAttributes(t *testing.T) {
	ctx := context.Background()
	parent := requireXattrDir(t)
	source := filepath.Join(parent, "source")
	destination := filepath.Join(parent, "destination")
	testutil.FailErr(t, "mkdir source", os.Mkdir(source, 0o750))
	nested := filepath.Join(source, "nested")
	testutil.FailErr(t, "mkdir nested", os.Mkdir(nested, 0o750))
	filePath := filepath.Join(nested, "tagged.txt")
	testutil.FailErr(t, "write file", os.WriteFile(filePath, []byte("hello"), 0o600))

	testutil.FailErr(t, "set root xattr", unix.Lsetxattr(source, "user.pw_root", []byte("root-tag"), 0))
	testutil.FailErr(t, "set dir xattr", unix.Lsetxattr(nested, "user.pw_dir", []byte("dir-tag"), 0))
	testutil.FailErr(t, "set file xattr", unix.Lsetxattr(filePath, "user.pw_file", []byte("file-tag"), 0))
	testutil.FailErr(t, "chmod file read-only", os.Chmod(filePath, 0o444))

	plan, rootMode, planDigest, err := PlanTreeExact(ctx, source)
	testutil.FailErr(t, "plan exact tree", err)
	testutil.FailErr(t, "copy exact tree", CopyTreeExact(ctx, source, destination, plan, rootMode, nil))

	if got := string(getXattr(t, destination, "user.pw_root")); got != "root-tag" {
		t.Fatalf("root xattr = %q want root-tag", got)
	}
	if got := string(getXattr(t, filepath.Join(destination, "nested"), "user.pw_dir")); got != "dir-tag" {
		t.Fatalf("dir xattr = %q want dir-tag", got)
	}
	if got := string(getXattr(t, filepath.Join(destination, "nested", "tagged.txt"), "user.pw_file")); got != "file-tag" {
		t.Fatalf("file xattr = %q want file-tag", got)
	}
	destDigest, err := TreeSHA256(ctx, destination)
	testutil.FailErr(t, "hash destination", err)
	if destDigest != planDigest {
		t.Fatalf("destination digest = %q want %q", destDigest, planDigest)
	}
}

func TestTreeSHA256ChangesWithExtendedAttributes(t *testing.T) {
	ctx := context.Background()
	root := requireXattrDir(t)
	filePath := filepath.Join(root, "doc.txt")
	testutil.FailErr(t, "write file", os.WriteFile(filePath, []byte("same"), 0o600))

	before, err := TreeSHA256(ctx, root)
	testutil.FailErr(t, "hash before", err)
	testutil.FailErr(t, "set xattr", unix.Lsetxattr(filePath, "user.pw_tag", []byte("v1"), 0))
	afterV1, err := TreeSHA256(ctx, root)
	testutil.FailErr(t, "hash after v1", err)
	if before == afterV1 {
		t.Fatal("TreeSHA256 did not change when an extended attribute was added")
	}
	testutil.FailErr(t, "update xattr", unix.Lsetxattr(filePath, "user.pw_tag", []byte("v2"), 0))
	afterV2, err := TreeSHA256(ctx, root)
	testutil.FailErr(t, "hash after v2", err)
	if afterV1 == afterV2 {
		t.Fatal("TreeSHA256 did not change when an extended attribute value changed")
	}
}

func TestCopyTreeExactRefusesChangedExtendedAttributes(t *testing.T) {
	ctx := context.Background()
	parent := requireXattrDir(t)
	source := filepath.Join(parent, "source")
	destination := filepath.Join(parent, "destination")
	testutil.FailErr(t, "mkdir source", os.Mkdir(source, 0o700))
	filePath := filepath.Join(source, "doc.txt")
	testutil.FailErr(t, "write file", os.WriteFile(filePath, []byte("same"), 0o600))
	testutil.FailErr(t, "set xattr", unix.Lsetxattr(filePath, "user.pw_tag", []byte("v1"), 0))

	plan, rootMode, _, err := PlanTreeExact(ctx, source)
	testutil.FailErr(t, "plan exact tree", err)
	testutil.FailErr(t, "mutate xattr after plan", unix.Lsetxattr(filePath, "user.pw_tag", []byte("v2"), 0))

	err = CopyTreeExact(ctx, source, destination, plan, rootMode, nil)
	if !errors.Is(err, ErrCopySourceChanged) {
		t.Fatalf("CopyTreeExact error = %v want ErrCopySourceChanged", err)
	}
}

func TestCopyTreeExactUnsupportedXattrNamesFileAndAttribute(t *testing.T) {
	ctx := context.Background()
	parent := requireXattrDir(t)
	source := filepath.Join(parent, "source")
	destination := filepath.Join(parent, "destination")
	nested := filepath.Join(source, "nested")
	testutil.FailErr(t, "mkdir nested", os.MkdirAll(nested, 0o700))
	filePath := filepath.Join(nested, "tagged.txt")
	testutil.FailErr(t, "write file", os.WriteFile(filePath, []byte("hello"), 0o600))
	testutil.FailErr(t, "set file xattr", unix.Lsetxattr(filePath, "user.pw_file", []byte("tag"), 0))

	plan, rootMode, _, err := PlanTreeExact(ctx, source)
	testutil.FailErr(t, "plan exact tree", err)

	origWrite := writeTreeXattrs
	t.Cleanup(func() { writeTreeXattrs = origWrite })
	writeTreeXattrs = func(p string, xattrs map[string][]byte) error {
		for name := range xattrs {
			return fmt.Errorf("write xattr %q on %q: %w", name, p, syscall.ENOTSUP)
		}
		return nil
	}

	err = CopyTreeExact(ctx, source, destination, plan, rootMode, &CopyTreeRecorder{TempName: ".tmp-stage-file"})
	if !errors.Is(err, syscall.ENOTSUP) {
		t.Fatalf("CopyTreeExact error = %v want ENOTSUP", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "nested/tagged.txt") || !strings.Contains(msg, "user.pw_file") {
		t.Fatalf("unsupported xattr error %q must name both file nested/tagged.txt and attribute user.pw_file", msg)
	}
}
