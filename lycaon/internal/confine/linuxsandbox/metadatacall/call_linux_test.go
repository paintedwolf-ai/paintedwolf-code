package metadatacall

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// fakeMemory holds what a call's arguments point at, by address.
type fakeMemory map[uint64][]byte

func (m fakeMemory) Read(address uint64, into []byte) error {
	if len(m[address]) < len(into) {
		return errors.New("unmapped")
	}
	copy(into, m[address])
	return nil
}

func (m fakeMemory) String(address uint64) (string, error) {
	raw, ok := m[address]
	if !ok {
		return "", errors.New("unmapped")
	}
	return string(raw), nil
}

func words(values ...int64) []byte {
	var raw []byte
	for _, v := range values {
		raw = binary.NativeEndian.AppendUint64(raw, uint64(v))
	}
	return raw
}

func TestDecodeReadsTheWholeChange(t *testing.T) {
	now := unix.Timespec{Nsec: unix.UTIME_NOW}
	memory := fakeMemory{
		1: []byte("user.note"), 2: []byte("value"), 3: {}, 4: []byte(strings.Repeat("n", 256)),
		10: words(5, 6, 7, unix.UTIME_OMIT), 11: words(0, unix.UTIME_OMIT, 0, unix.UTIME_OMIT),
		20: {1, 0, 0, 0},
	}
	atCwd := uint64(0xffffffffffffff9c)
	for _, tc := range []struct {
		name   string
		nr     uint32
		args   [6]uint64
		file   Operand
		change Change
		errno  unix.Errno
	}{
		{"fchmod", unix.SYS_FCHMOD, [6]uint64{11, 0o644}, Operand{Directory: 11, Empty: true, Open: true}, Change{Operation: mode, Mode: 0o644}, 0},
		{"fchmodat2 without following", unix.SYS_FCHMODAT2, [6]uint64{21, 42, 0o600, unix.AT_SYMLINK_NOFOLLOW}, Operand{Directory: 21, Address: 42, NoFollow: true}, Change{Operation: mode, Mode: 0o600}, 0},
		{"fchmodat2 with an unknown flag", unix.SYS_FCHMODAT2, [6]uint64{21, 42, 0o644, 1 << 13}, Operand{}, Change{}, unix.EINVAL},
		{"fchownat", unix.SYS_FCHOWNAT, [6]uint64{21, 42, 0xffffffff, 7, unix.AT_EMPTY_PATH | unix.AT_SYMLINK_NOFOLLOW}, Operand{Directory: 21, Address: 42, Empty: true, NoFollow: true}, Change{Operation: owner, UID: -1, GID: 7}, 0},
		{"utimensat on a descriptor", unix.SYS_UTIMENSAT, [6]uint64{21, 0, 0}, Operand{Directory: 21, Empty: true, Open: true}, Change{Operation: times, Times: [2]unix.Timespec{now, now}}, 0},
		{"utimensat without a path", unix.SYS_UTIMENSAT, [6]uint64{atCwd, 0, 0}, Operand{Directory: unix.AT_FDCWD}, Change{Operation: times, Times: [2]unix.Timespec{now, now}}, 0},
		{"utimensat", unix.SYS_UTIMENSAT, [6]uint64{21, 42, 10}, Operand{Directory: 21, Address: 42}, Change{Operation: times, Times: [2]unix.Timespec{{Sec: 5, Nsec: 6}, {Sec: 7, Nsec: unix.UTIME_OMIT}}}, 0},
		{"utimensat changing neither time", unix.SYS_UTIMENSAT, [6]uint64{21, 42, 11}, Operand{Directory: 21, Address: 42}, Change{}, 0},
		{"utimensat with unreadable times", unix.SYS_UTIMENSAT, [6]uint64{21, 42, 99}, Operand{Directory: 21, Address: 42}, Change{}, unix.EFAULT},
		{"lsetxattr", unix.SYS_LSETXATTR, [6]uint64{42, 1, 2, 5, unix.XATTR_CREATE}, Operand{Directory: unix.AT_FDCWD, Address: 42, NoFollow: true}, Change{Operation: xattr, Name: "user.note", Value: []byte("value"), Flags: unix.XATTR_CREATE}, 0},
		{"setxattr with an unreadable value", unix.SYS_SETXATTR, [6]uint64{42, 1, 99, 5}, Operand{Directory: unix.AT_FDCWD, Address: 42}, Change{}, unix.EFAULT},
		{"setxattr with an oversized value", unix.SYS_SETXATTR, [6]uint64{42, 1, 2, 65537}, Operand{Directory: unix.AT_FDCWD, Address: 42}, Change{}, unix.E2BIG},
		{"removexattr", unix.SYS_REMOVEXATTR, [6]uint64{42, 1}, Operand{Directory: unix.AT_FDCWD, Address: 42}, Change{Operation: xattr, Name: "user.note", Remove: true}, 0},
		{"removexattr without a name", unix.SYS_REMOVEXATTR, [6]uint64{42, 3}, Operand{Directory: unix.AT_FDCWD, Address: 42}, Change{}, unix.ERANGE},
		{"removexattr with an oversized name", unix.SYS_REMOVEXATTR, [6]uint64{42, 4}, Operand{Directory: unix.AT_FDCWD, Address: 42}, Change{}, unix.ERANGE},
		{"file flags", unix.SYS_IOCTL, [6]uint64{7, unix.FS_IOC_SETFLAGS, 20}, Operand{Directory: 7, Empty: true, Open: true}, Change{Operation: flags, Request: unix.FS_IOC_SETFLAGS, Value: []byte{1, 0, 0, 0}}, 0},
		{"file flags that cannot be read", unix.SYS_IOCTL, [6]uint64{7, fsIocFsSetXattr, 20}, Operand{}, Change{}, unix.EFAULT},
	} {
		file, change, errno, ok := Decode(tc.nr, tc.args, memory)
		if !ok || file != tc.file || !reflect.DeepEqual(change, tc.change) || errno != tc.errno {
			t.Errorf("%s: got %+v %+v %v %v, want %+v %+v %v", tc.name, file, change, errno, ok, tc.file, tc.change, tc.errno)
		}
		if tc.nr != unix.SYS_IOCTL && !slices.Contains(Numbers(), tc.nr) {
			t.Errorf("%s: the filter does not list the call", tc.name)
		}
	}
	for _, args := range [][6]uint64{{0, unix.TCGETS}, {0, unix.FS_IOC_GETFLAGS}} {
		if _, _, _, ok := Decode(unix.SYS_IOCTL, args, memory); ok {
			t.Errorf("ioctl %#x classified as a change", args[1])
		}
	}
	if _, _, _, ok := Decode(unix.SYS_READ, [6]uint64{}, memory); ok {
		t.Error("read classified as a change")
	}
}

func TestChangesReachThePinnedFile(t *testing.T) {
	target := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal("create the target:", err)
	}
	fd, err := unix.Open(target, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal("pin the target:", err)
	}
	defer func() { _ = unix.Close(fd) }()
	// The name now leads elsewhere; only the pinned file may change.
	moved := target + ".moved"
	if err := errors.Join(os.Rename(target, moved), os.WriteFile(target, []byte("y"), 0o644)); err != nil {
		t.Fatal("replace the target:", err)
	}
	large := bytes.Repeat([]byte{0xff}, maxXattrSize)
	for _, change := range []Change{
		{Operation: mode, Mode: 0o600},
		{Operation: owner, UID: -1, GID: -1},
		{Operation: times, Times: [2]unix.Timespec{{Sec: 100}, {Sec: 200}}},
		{Operation: xattr, Name: "user.keep", Value: []byte("kept")},
		{Operation: xattr, Name: "user.drop", Value: []byte("dropped")},
		{Operation: xattr, Name: "user.drop", Remove: true},
		{Operation: xattr, Name: strings.Repeat("\x01", maxXattrName), Value: large},
	} {
		raw, err := change.Encode()
		if err != nil || len(raw) > MaxEncoded {
			t.Fatalf("%s: encoded to %d bytes, %v", change.Operation, len(raw), err)
		}
		decoded, err := DecodeChange(raw)
		if err != nil || !reflect.DeepEqual(decoded, change) {
			t.Fatalf("%s: decoded %+v, %v", change.Operation, decoded, err)
		}
		if len(change.Value) == maxXattrSize {
			continue
		}
		if err := decoded.Apply(fd); err != nil {
			t.Fatalf("%s: %v", change.Operation, err)
		}
	}
	var changed, other unix.Stat_t
	if err := errors.Join(unix.Stat(moved, &changed), unix.Stat(target, &other)); err != nil {
		t.Fatal("inspect both files:", err)
	}
	if changed.Mode&0o777 != 0o600 || changed.Mtim.Sec != 200 || other.Mode&0o777 != 0o644 || other.Mtim.Sec == 200 {
		t.Fatalf("pinned file %+v, file at its old name %+v", changed, other)
	}
	value := make([]byte, 16)
	if n, err := unix.Getxattr(moved, "user.keep", value); err != nil || string(value[:n]) != "kept" {
		t.Fatalf("attribute %q, %v", value[:max(n, 0)], err)
	}
	if _, err := unix.Getxattr(moved, "user.drop", value); !errors.Is(err, unix.ENODATA) {
		t.Fatalf("removed attribute: %v", err)
	}
	if err := (Change{Operation: flags, Request: unix.FS_IOC_SETFLAGS, Value: []byte{0}}).Apply(fd); !errors.Is(err, unix.EINVAL) {
		t.Fatalf("flags of the wrong size: %v", err)
	}
	if err := (Change{}).Apply(fd); !errors.Is(err, unix.EINVAL) {
		t.Fatalf("a change without an operation: %v", err)
	}
}
