package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// openWatch counts opens of files and directories under a tree, from the
// kernel, whichever process opens them.
type openWatch struct {
	file      *os.File
	markDir   string
	markWD    int32
	opens     atomic.Int64
	overflow  atomic.Bool
	done      chan struct{}
	mu        sync.Mutex
	cond      *sync.Cond
	marksSent int64
	marksSeen int64
	closed    bool
}

func watchOpens(root string) (*openWatch, error) {
	// A nonblocking descriptor joins the runtime poller, so Close ends a pending read.
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	// Dedicated marker directory outside root lets Count emit an IN_ATTRIB barrier
	// on the same inotify fd and wait until all earlier IN_OPEN events are drained.
	markDir, err := os.MkdirTemp("", "painted-wolf-openwatch-mark-*")
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	markWD, err := unix.InotifyAddWatch(fd, markDir, unix.IN_ATTRIB)
	if err != nil {
		_ = unix.Close(fd)
		_ = os.RemoveAll(markDir)
		return nil, err
	}
	// Walking opens each directory, so every watch is added after the walk.
	var directories []string
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			directories = append(directories, path)
		}
		return err
	})
	for _, directory := range directories {
		if err != nil {
			break
		}
		_, err = unix.InotifyAddWatch(fd, directory, unix.IN_OPEN)
	}
	if err != nil {
		_ = unix.Close(fd)
		_ = os.RemoveAll(markDir)
		return nil, err
	}
	w := &openWatch{
		file:    os.NewFile(uintptr(fd), "inotify"),
		markDir: markDir,
		markWD:  int32(markWD), //nolint:gosec // The kernel returns a watch number as a C int.
		done:    make(chan struct{}),
	}
	w.cond = sync.NewCond(&w.mu)
	go w.read()
	return w, nil
}

func (w *openWatch) read() {
	defer func() {
		w.mu.Lock()
		w.closed = true
		w.cond.Broadcast()
		w.mu.Unlock()
		close(w.done)
	}()
	buffer := make([]byte, 64<<10)
	for {
		n, err := w.file.Read(buffer)
		if err != nil || n <= 0 {
			return
		}
		var marks int64
		var sawOverflow bool
		for offset := 0; offset+unix.SizeofInotifyEvent <= n; {
			event := (*unix.InotifyEvent)(unsafe.Pointer(&buffer[offset])) // #nosec G103 -- kernel event layout
			switch {
			case event.Mask&unix.IN_Q_OVERFLOW != 0:
				w.overflow.Store(true)
				sawOverflow = true
			case event.Wd == w.markWD && event.Mask&unix.IN_ATTRIB != 0:
				marks++
			case event.Mask&unix.IN_OPEN != 0:
				w.opens.Add(1)
			}
			offset += unix.SizeofInotifyEvent + int(event.Len)
		}
		if marks > 0 || sawOverflow {
			w.mu.Lock()
			w.marksSeen += marks
			w.cond.Broadcast()
			w.mu.Unlock()
		}
	}
}

// Count drains queued events through an end-mark event of our own before
// returning the opens seen so far; an overflowed queue or failed barrier reads -1.
func (w *openWatch) Count() int64 {
	if w.overflow.Load() {
		return -1
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return -1
	}
	target := w.marksSent + 1
	now := time.Now()
	if err := os.Chtimes(w.markDir, now, now); err != nil {
		w.mu.Unlock()
		return -1
	}
	w.marksSent = target
	for !w.closed && !w.overflow.Load() && w.marksSeen < target {
		w.cond.Wait()
	}
	unconfirmed := w.closed && w.marksSeen < target
	w.mu.Unlock()
	if w.overflow.Load() || unconfirmed {
		return -1
	}
	return w.opens.Load()
}

func (w *openWatch) Close() error {
	err := w.file.Close()
	<-w.done
	if w.markDir != "" {
		_ = os.RemoveAll(w.markDir)
	}
	return err
}
