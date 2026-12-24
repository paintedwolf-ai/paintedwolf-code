//go:build darwin

package pathnotice

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"github.com/lycaon/lycaon/internal/descriptors"
	"golang.org/x/sys/unix"
)

const (
	fileNotes = unix.NOTE_WRITE | unix.NOTE_EXTEND | unix.NOTE_ATTRIB | unix.NOTE_LINK | goneNotes
	goneNotes = unix.NOTE_DELETE | unix.NOTE_RENAME | unix.NOTE_REVOKE
	stopIdent = 1
)

// kernel is one kqueue. macOS announces a store through a mapping when the
// program flushes or unmaps the file.
type kernel struct {
	queue int
	files map[int]*os.File
}

func newKernel() (*kernel, error) {
	queue, err := unix.Kqueue()
	if err != nil {
		return nil, fmt.Errorf("open kernel notices: %w", err)
	}
	unix.CloseOnExec(queue)
	stop := unix.Kevent_t{Ident: stopIdent, Filter: unix.EVFILT_USER, Flags: unix.EV_ADD | unix.EV_CLEAR}
	if _, err := unix.Kevent(queue, []unix.Kevent_t{stop}, nil, nil); err != nil {
		return nil, errors.Join(fmt.Errorf("arm kernel notices: %w", err), unix.Close(queue))
	}
	return &kernel{queue: queue, files: make(map[int]*os.File)}, nil
}

func (k *kernel) add(path string) (int, fs.FileInfo, *descriptors.Lease, error) {
	lease, ok := descriptors.Process().TryAcquire(descriptors.Watch, 1)
	if !ok {
		return 0, nil, nil, ErrLimit
	}
	fail := func(err error) (int, fs.FileInfo, *descriptors.Lease, error) {
		lease.Release()
		return 0, nil, nil, err
	}
	file, err := os.OpenFile(path, unix.O_EVTONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fail(err)
	}
	info, err := file.Stat()
	if err != nil {
		return fail(errors.Join(err, file.Close()))
	}
	id := int(file.Fd())
	change := unix.Kevent_t{Fflags: fileNotes}
	unix.SetKevent(&change, id, unix.EVFILT_VNODE, unix.EV_ADD|unix.EV_CLEAR)
	if _, err := unix.Kevent(k.queue, []unix.Kevent_t{change}, nil, nil); err != nil {
		return fail(errors.Join(fmt.Errorf("follow %s: %w", path, err), file.Close()))
	}
	lease.Attach(uintptr(id))
	k.files[id] = file
	return id, info, lease, nil
}

func (k *kernel) remove(id int, lease *descriptors.Lease) {
	lease.BeforeClose()
	_ = k.files[id].Close()
	delete(k.files, id)
	lease.Release()
}

func (k *kernel) stop() {
	wake := unix.Kevent_t{Ident: stopIdent, Filter: unix.EVFILT_USER, Fflags: unix.NOTE_TRIGGER}
	_, _ = unix.Kevent(k.queue, []unix.Kevent_t{wake}, nil, nil)
}

func (k *kernel) run(changed func(id int, gone bool)) {
	defer func() { _ = unix.Close(k.queue) }()
	events := make([]unix.Kevent_t, 64)
	for {
		n, err := unix.Kevent(k.queue, nil, events, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			changed(lostAll, true)
			return
		}
		for _, event := range events[:n] {
			if event.Filter == unix.EVFILT_USER {
				return
			}
			changed(int(event.Ident), event.Fflags&goneNotes != 0) //nolint:gosec // Ident is the descriptor given to add.
		}
	}
}
