package metadatacall

import (
	"encoding/json"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Change is one attribute change, with the caller's own copy of every value.
type Change struct {
	// Operation names the change in the macOS kernel's vocabulary.
	Operation string           `json:"operation"`
	Mode      uint32           `json:"mode,omitempty"`
	UID       int32            `json:"uid,omitempty"`
	GID       int32            `json:"gid,omitempty"`
	Times     [2]unix.Timespec `json:"times"`
	// Name is the extended attribute that Value sets, or that Remove removes.
	Name   string `json:"name,omitempty"`
	Remove bool   `json:"remove,omitempty"`
	Flags  int32  `json:"flags,omitempty"`
	// Request is the ioctl that sets the file flags in Value.
	Request uint32 `json:"request,omitempty"`
	Value   []byte `json:"value,omitempty"`
}

// MaxEncoded bounds an encoded change: the largest attribute value in base64,
// and the other fields.
const MaxEncoded = (maxXattrSize+2)/3*4 + 6*maxXattrName + 1024

// Encode writes the change for DecodeChange.
func (c Change) Encode() (string, error) {
	raw, err := json.Marshal(c)
	return string(raw), err
}

// DecodeChange reads what Encode wrote.
func DecodeChange(raw string) (Change, error) {
	var c Change
	err := json.Unmarshal([]byte(raw), &c)
	return c, err
}

// Apply makes the change on the file handle pins, which may be a path-only
// descriptor. No name is resolved again.
func (c Change) Apply(handle int) error {
	pinned := "/proc/self/fd/" + strconv.Itoa(handle)
	switch c.Operation {
	case mode:
		return unix.Fchmodat(unix.AT_FDCWD, pinned, c.Mode, 0)
	case owner:
		return unix.Fchownat(handle, "", int(c.UID), int(c.GID), unix.AT_EMPTY_PATH)
	case times:
		return unix.UtimesNanoAt(handle, "", c.Times[:], unix.AT_EMPTY_PATH)
	case xattr:
		if c.Remove {
			return unix.Removexattr(pinned, c.Name)
		}
		return unix.Setxattr(pinned, c.Name, c.Value, int(c.Flags))
	case flags:
		return c.setFlags(handle, pinned)
	}
	return unix.EINVAL
}

// setFlags needs a descriptor open for more than its path, and opens one only
// on a file or directory: opening anything else can act on a device.
func (c Change) setFlags(handle int, pinned string) error {
	var st unix.Stat_t
	if err := unix.Fstat(handle, &st); err != nil {
		return err
	}
	if kind := st.Mode & unix.S_IFMT; kind != unix.S_IFREG && kind != unix.S_IFDIR {
		return unix.ENOTTY
	}
	if size, ok := flagRequests[c.Request]; !ok || len(c.Value) != size {
		return unix.EINVAL
	}
	fd, err := unix.Open(pinned, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(c.Request), uintptr(unsafe.Pointer(&c.Value[0]))); errno != 0 {
		return errno
	}
	return nil
}
