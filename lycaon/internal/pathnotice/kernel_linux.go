//go:build linux

package pathnotice

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/lycaon/lycaon/internal/descriptors"
	"golang.org/x/sys/unix"
)

const (
	folderNotes = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_ATTRIB | selfNotes
	// Linux sends nothing for a store through a mapping. IN_CLOSE_WRITE comes
	// once the program unmaps a file it opened for writing.
	fileNotes = unix.IN_MODIFY | unix.IN_CLOSE_WRITE | unix.IN_ATTRIB | selfNotes
	selfNotes = unix.IN_DELETE_SELF | unix.IN_MOVE_SELF
	goneNotes = selfNotes | unix.IN_IGNORED | unix.IN_UNMOUNT
)

// kernel is one inotify instance.
type kernel struct {
	queue *os.File
	fd    int
	lease *descriptors.Lease
}

func newKernel() (*kernel, error) {
	lease, ok := descriptors.Process().TryAcquire(descriptors.Watch, 1)
	if !ok {
		return nil, ErrLimit
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		lease.Release()
		return nil, fmt.Errorf("open kernel notices: %w", err)
	}
	lease.Attach(uintptr(fd))
	return &kernel{queue: os.NewFile(uintptr(fd), "inotify"), fd: fd, lease: lease}, nil
}

// add registers the entry it opened, not whatever has the name by then.
func (k *kernel) add(path string) (int, fs.FileInfo, *descriptors.Lease, error) {
	file, err := os.OpenFile(path, unix.O_PATH, 0)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return 0, nil, nil, err
	}
	notes := uint32(fileNotes)
	if info.IsDir() {
		notes = folderNotes
	}
	id, err := unix.InotifyAddWatch(k.fd, fmt.Sprintf("/proc/self/fd/%d", file.Fd()), notes)
	if errors.Is(err, unix.ENOSPC) {
		return 0, nil, nil, ErrLimit
	}
	if err != nil {
		return 0, nil, nil, fmt.Errorf("follow %s: %w", path, err)
	}
	return id, info, nil, nil
}

func (k *kernel) remove(id int, _ *descriptors.Lease) {
	_, _ = unix.InotifyRmWatch(k.fd, uint32(id)) //nolint:gosec // id came from InotifyAddWatch.
}

func (k *kernel) stop() {
	k.lease.BeforeClose()
	_ = k.queue.Close()
	k.lease.Release()
}

func (k *kernel) run(changed func(id int, gone bool)) {
	buffer := make([]byte, 64<<10)
	for {
		n, err := k.queue.Read(buffer)
		if err != nil {
			// After stop this reaches no entry.
			changed(lostAll, true)
			return
		}
		for rest := buffer[:n]; len(rest) >= unix.SizeofInotifyEvent; {
			id := int(int32(binary.NativeEndian.Uint32(rest))) //nolint:gosec // The kernel writes the id as a signed number.
			mask := binary.NativeEndian.Uint32(rest[4:])
			rest = rest[unix.SizeofInotifyEvent+int(binary.NativeEndian.Uint32(rest[12:])):]
			if mask&unix.IN_Q_OVERFLOW != 0 {
				id = lostAll
			}
			changed(id, mask&goneNotes != 0)
		}
	}
}
