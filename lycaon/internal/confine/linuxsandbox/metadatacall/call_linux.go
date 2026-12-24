// Package metadatacall reads the attribute changes a program asks the kernel
// for and makes them on a file the caller already holds open.
package metadatacall

import (
	"encoding/binary"
	"slices"

	"golang.org/x/sys/unix"
)

const (
	mode  = "file-write-mode"
	owner = "file-write-owner"
	times = "file-write-times"
	xattr = "file-write-xattr"
	flags = "file-write-flags"
)

// layout is how a call names the file it changes.
type layout uint8

const (
	path layout = iota
	link
	fd
	at
)

// form is how a call carries the change.
type form uint8

const (
	setMode form = iota
	setOwner
	setTimespec
	setTimeval
	setUtimbuf
	setXattr
	removeXattr
)

type entry struct {
	operation string
	layout    layout
	form      form
	// flagsArg is the argument holding the AT_* flags, or 0 for a call without them.
	flagsArg int
}

var calls = map[uint32]entry{
	unix.SYS_FCHMOD:       {mode, fd, setMode, 0},
	unix.SYS_FCHMODAT:     {mode, at, setMode, 0},
	unix.SYS_FCHMODAT2:    {mode, at, setMode, 3},
	unix.SYS_FCHOWN:       {owner, fd, setOwner, 0},
	unix.SYS_FCHOWNAT:     {owner, at, setOwner, 4},
	unix.SYS_UTIMENSAT:    {times, at, setTimespec, 3},
	unix.SYS_SETXATTR:     {xattr, path, setXattr, 0},
	unix.SYS_LSETXATTR:    {xattr, link, setXattr, 0},
	unix.SYS_FSETXATTR:    {xattr, fd, setXattr, 0},
	unix.SYS_REMOVEXATTR:  {xattr, path, removeXattr, 0},
	unix.SYS_LREMOVEXATTR: {xattr, link, removeXattr, 0},
	unix.SYS_FREMOVEXATTR: {xattr, fd, removeXattr, 0},
}

func init() { addLegacy(calls) }

// flagRequests are the ioctl requests that set a file's flags, with the size
// of what each reads.
var flagRequests = map[uint32]int{
	unix.FS_IOC_SETFLAGS: 4,
	fsIocFsSetXattr:      28,
}

const fsIocFsSetXattr = 0x401c5820

// Observes reports whether the syscall can change a file's attributes.
func Observes(nr uint32) bool {
	_, ok := calls[nr]
	return ok || nr == unix.SYS_IOCTL
}

// Numbers lists the native syscalls that always change attributes.
func Numbers() []uint32 { return sortedKeys(calls) }

// Requests lists the ioctl requests that change attributes.
func Requests() []uint32 { return sortedKeys(flagRequests) }

func sortedKeys[V any](m map[uint32]V) []uint32 {
	list := make([]uint32, 0, len(m))
	for nr := range m {
		list = append(list, nr)
	}
	slices.Sort(list)
	return list
}

// Operand names the file a call changes.
type Operand struct {
	Directory int32
	Address   uint64
	// Empty admits an empty path, which names Directory itself.
	Empty    bool
	NoFollow bool
	// Open requires a descriptor that is open for more than its path.
	Open bool
}

// Memory reads the calling program.
type Memory interface {
	Read(address uint64, into []byte) error
	String(address uint64) (string, error)
}

const (
	maxXattrName = 255
	maxXattrSize = 65536
)

// Decode reads one call. A zero change with no error asks for nothing, and
// the kernel answers it without looking at the file.
func Decode(nr uint32, args [6]uint64, memory Memory) (Operand, Change, unix.Errno, bool) {
	if nr == unix.SYS_IOCTL {
		size, ok := flagRequests[uint32(args[1])]
		if !ok {
			return Operand{}, Change{}, 0, false
		}
		change := Change{Operation: flags, Request: uint32(args[1]), Value: make([]byte, size)}
		if memory.Read(args[2], change.Value) != nil {
			return Operand{}, Change{}, unix.EFAULT, true
		}
		return Operand{Directory: int32(args[0]), Empty: true, Open: true}, change, 0, true
	}
	e, ok := calls[nr]
	if !ok {
		return Operand{}, Change{}, 0, false
	}
	o, rest := e.operand(args)
	if e.flagsArg != 0 {
		set := uint32(args[e.flagsArg])
		if set & ^uint32(unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW) != 0 {
			return Operand{}, Change{}, unix.EINVAL, true
		}
		o.NoFollow = set&unix.AT_SYMLINK_NOFOLLOW != 0
		o.Empty = o.Empty || set&unix.AT_EMPTY_PATH != 0
	}
	change, errno := e.change(rest, memory)
	return o, change, errno, true
}

// operand places the file, and returns the arguments that follow it.
func (e entry) operand(args [6]uint64) (Operand, []uint64) {
	switch e.layout {
	case path, link:
		return Operand{Directory: unix.AT_FDCWD, Address: args[0], NoFollow: e.layout == link}, args[1:]
	case fd:
		return Operand{Directory: int32(args[0]), Empty: true, Open: true}, args[1:]
	default:
		o := Operand{Directory: int32(args[0]), Address: args[1]}
		// A null path makes the time calls change the descriptor itself.
		if o.Address == 0 && e.operation == times && o.Directory != unix.AT_FDCWD {
			o.Empty, o.Open = true, true
		}
		return o, args[2:]
	}
}

func (e entry) change(args []uint64, memory Memory) (Change, unix.Errno) {
	c := Change{Operation: e.operation}
	switch e.form {
	case setMode:
		c.Mode = uint32(args[0])
	case setOwner:
		c.UID, c.GID = int32(args[0]), int32(args[1])
	case setTimespec, setTimeval, setUtimbuf:
		return e.times(c, args[0], memory)
	case setXattr, removeXattr:
		name, err := memory.String(args[0])
		if err != nil {
			return Change{}, unix.EFAULT
		}
		if name == "" || len(name) > maxXattrName {
			return Change{}, unix.ERANGE
		}
		c.Name = name
		if e.form == removeXattr {
			c.Remove = true
			break
		}
		size := args[2]
		if size > maxXattrSize {
			return Change{}, unix.E2BIG
		}
		c.Value, c.Flags = make([]byte, size), int32(args[3])
		if memory.Read(args[1], c.Value) != nil {
			return Change{}, unix.EFAULT
		}
	}
	return c, 0
}

func (e entry) times(c Change, address uint64, memory Memory) (Change, unix.Errno) {
	c.Times = [2]unix.Timespec{{Nsec: unix.UTIME_NOW}, {Nsec: unix.UTIME_NOW}}
	if address == 0 {
		return c, 0
	}
	raw := make([]byte, 32)
	if e.form == setUtimbuf {
		raw = raw[:16]
	}
	if memory.Read(address, raw) != nil {
		return Change{}, unix.EFAULT
	}
	word := func(i int) int64 { return int64(binary.NativeEndian.Uint64(raw[8*i:])) }
	switch e.form {
	case setUtimbuf:
		c.Times = [2]unix.Timespec{{Sec: word(0)}, {Sec: word(1)}}
	case setTimeval:
		if word(1) < 0 || word(1) >= 1_000_000 || word(3) < 0 || word(3) >= 1_000_000 {
			return Change{}, unix.EINVAL
		}
		c.Times = [2]unix.Timespec{{Sec: word(0), Nsec: word(1) * 1000}, {Sec: word(2), Nsec: word(3) * 1000}}
	default:
		if word(1) == unix.UTIME_OMIT && word(3) == unix.UTIME_OMIT {
			return Change{}, 0
		}
		c.Times = [2]unix.Timespec{{Sec: word(0), Nsec: word(1)}, {Sec: word(2), Nsec: word(3)}}
	}
	return c, 0
}
