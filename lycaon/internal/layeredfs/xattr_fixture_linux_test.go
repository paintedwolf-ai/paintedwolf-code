//go:build linux

package layeredfs

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

const (
	platformPrimaryTestXattr   = "user.layeredfs.quarantine"
	platformSecondaryTestXattr = "user.layeredfs.custom"
)

func TestStatNlinkClampsToUint32(t *testing.T) {
	var st unix.Stat_t
	switch nlink := any(&st.Nlink).(type) {
	case *uint64:
		cases := []struct {
			in   uint64
			want uint32
		}{
			{0, 0},
			{1, 1},
			{math.MaxUint32, math.MaxUint32},
			{uint64(math.MaxUint32) + 1, math.MaxUint32},
			{math.MaxUint64, math.MaxUint32},
		}
		for _, tc := range cases {
			*nlink = tc.in
			if got := statNlink(st); got != tc.want {
				t.Fatalf("statNlink(%d) = %d, want %d", tc.in, got, tc.want)
			}
		}
	case *uint32:
		for _, want := range []uint32{0, 1, math.MaxUint32} {
			*nlink = want
			if got := statNlink(st); got != want {
				t.Fatalf("statNlink(%d) = %d, want %d", want, got, want)
			}
		}
	default:
		t.Fatalf("unexpected unix.Stat_t.Nlink type %T", nlink)
	}
}

func TestListXattrSymlinkProcPath(t *testing.T) {
	dir := t.TempDir()
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open temp dir fd: %v", err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	procEntry := func(name string) string {
		return fmt.Sprintf("/proc/self/fd/%d/%s", dirFD, name)
	}

	// Missing path surfaces non-ignorable ENOENT.
	if _, err := listXattrSymlinkProcPath(procEntry("missing")); !errors.Is(err, unix.ENOENT) {
		t.Fatalf("expected ENOENT for missing path, got %v", err)
	}

	// Regular file starts without the two user fixture xattrs.
	filePath := filepath.Join(dir, "probe")
	if err := os.WriteFile(filePath, []byte("probe"), 0o600); err != nil {
		t.Fatalf("write probe file: %v", err)
	}
	got, err := listXattrSymlinkProcPath(procEntry("probe"))
	if err != nil {
		t.Fatalf("listXattrSymlinkProcPath(fresh) unexpected err: %v", err)
	}
	if _, ok := got[platformPrimaryTestXattr]; ok {
		t.Fatalf("unexpected %s on fresh file: %v", platformPrimaryTestXattr, got)
	}
	if _, ok := got[platformSecondaryTestXattr]; ok {
		t.Fatalf("unexpected %s on fresh file: %v", platformSecondaryTestXattr, got)
	}

	// Non-empty binary and empty xattr values are read back via /proc/self/fd/<dirFD>/<name>.
	binaryVal := []byte{0x00, 0x01, 0xff, 'a', 'b'}
	if err := unix.Setxattr(filePath, platformPrimaryTestXattr, binaryVal, 0); err != nil {
		t.Fatalf("setxattr primary: %v", err)
	}
	if err := unix.Setxattr(filePath, platformSecondaryTestXattr, []byte{}, 0); err != nil {
		t.Fatalf("setxattr secondary: %v", err)
	}
	got, err = listXattrSymlinkProcPath(procEntry("probe"))
	if err != nil {
		t.Fatalf("listXattrSymlinkProcPath(populated) unexpected err: %v", err)
	}
	if !bytes.Equal(got[platformPrimaryTestXattr], binaryVal) {
		t.Fatalf("primary xattr = %x, want %x", got[platformPrimaryTestXattr], binaryVal)
	}
	if val, ok := got[platformSecondaryTestXattr]; !ok || len(val) != 0 {
		t.Fatalf("secondary xattr = (%q, %v), want empty present value", val, ok)
	}

	// No-follow semantics: symlink pointing at probe must NOT leak probe's xattrs.
	linkPath := filepath.Join(dir, "link")
	if err := os.Symlink(filePath, linkPath); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	linkAttrs, err := listXattrSymlinkProcPath(procEntry("link"))
	if err != nil {
		t.Fatalf("listXattrSymlinkProcPath(symlink) unexpected err: %v", err)
	}
	if _, leaked := linkAttrs[platformPrimaryTestXattr]; leaked {
		t.Fatalf("symlink xattr read followed target and leaked %s: %v", platformPrimaryTestXattr, linkAttrs)
	}
	if _, leaked := linkAttrs[platformSecondaryTestXattr]; leaked {
		t.Fatalf("symlink xattr read followed target and leaked %s: %v", platformSecondaryTestXattr, linkAttrs)
	}
}
