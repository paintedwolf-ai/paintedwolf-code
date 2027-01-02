package debugretention

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Stream is the underlying file handle used by File. *os.File satisfies it.
type Stream interface {
	Write(p []byte) (int, error)
	Truncate(size int64) error
	Seek(offset int64, whence int) (int64, error)
	Close() error
}

// File is an append writer that continues in a next part file at its byte cap
// (when opened by path) or starts a fresh segment on a single injected stream.
type File struct {
	mu       sync.Mutex
	basePath string
	part     int
	file     Stream
	size     int64
	maxBytes int64
	broken   error
	openNext func(part int) (Stream, error)
}

// NewFile wraps an open Stream with capped append and partial-write rollback.
func NewFile(stream Stream, initialSize, maxBytes int64) (*File, error) {
	if stream == nil {
		return nil, os.ErrInvalid
	}
	if maxBytes <= 0 {
		maxBytes = DefaultConfig().MaxFileBytes
	}
	if initialSize < 0 {
		initialSize = 0
	}
	return &File{file: stream, part: 1, size: initialSize, maxBytes: maxBytes}, nil
}

// OpenFile opens a capped diagnostic append stream that continues in numbered
// part files in the same directory when a write would exceed maxBytes.
func OpenFile(path string, maxBytes int64) (*File, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("debug log path is empty")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultConfig().MaxFileBytes
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create debug log dir: %w", err)
	}
	part := 1
	openPath := path
	if existing, err := PartNumbers(path); err == nil && len(existing) > 0 {
		last := existing[len(existing)-1]
		part = last.Number
		openPath = last.Path
	}
	f, err := os.OpenFile(openPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- configured capture path
	if err != nil {
		return nil, fmt.Errorf("open debug log: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat debug log: %w", err)
	}
	wrapped, err := NewFile(f, info.Size(), maxBytes)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	wrapped.basePath = path
	wrapped.part = part
	wrapped.openNext = func(nextPart int) (Stream, error) {
		nextPath := PartPath(path, nextPart)
		return os.OpenFile(nextPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- configured capture path
	}
	return wrapped, nil
}

// Part returns the 1-based part number currently being written.
func (f *File) Part() int {
	if f == nil {
		return 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.part
}

// ContinuesInNextPart reports whether hitting the file cap rolls over to a new
// part file rather than truncating the current stream in place.
func (f *File) ContinuesInNextPart() bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openNext != nil
}

// MaxBytes returns the configured byte cap of the file.
func (f *File) MaxBytes() int64 {
	if f == nil {
		return 0
	}
	return f.maxBytes
}

// FitsWithoutTruncation reports whether writing n bytes fits in the current
// segment without truncating the file.
func (f *File) FitsWithoutTruncation(n int) bool {
	if f == nil || n < 0 {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.file == nil || f.broken != nil {
		return false
	}
	return f.size+int64(n) <= f.maxBytes
}

func (f *File) Write(p []byte) (int, error) {
	if f == nil {
		return 0, os.ErrInvalid
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.file == nil {
		return 0, os.ErrClosed
	}
	if f.broken != nil {
		return 0, f.broken
	}
	if int64(len(p)) > f.maxBytes {
		return 0, fmt.Errorf("debug record exceeds %d-byte file cap", f.maxBytes)
	}
	priorSize := f.size
	if f.size+int64(len(p)) > f.maxBytes {
		if f.openNext != nil {
			return f.writeNextPartLocked(p)
		}
		if err := f.file.Truncate(0); err != nil {
			return 0, err
		}
		if _, err := f.file.Seek(0, io.SeekStart); err != nil {
			f.broken = fmt.Errorf("debug log seek after truncate failed: %w", err)
			return 0, f.broken
		}
		f.size = 0
		priorSize = 0
	}
	n, err := f.file.Write(p)
	if err == nil && n == len(p) {
		f.size += int64(n)
		return n, nil
	}
	if err == nil {
		err = io.ErrShortWrite
	}
	if n > 0 {
		if rbErr := f.rollbackLocked(priorSize); rbErr != nil {
			f.broken = fmt.Errorf("debug log partial write rollback failed: %w", rbErr)
			return 0, fmt.Errorf("%w (rollback failed: %w)", err, rbErr)
		}
	}
	return 0, err
}

func (f *File) writeNextPartLocked(p []byte) (int, error) {
	nextPart := f.part + 1
	nextStream, err := f.openNext(nextPart)
	if err != nil {
		return 0, err
	}
	n, wErr := nextStream.Write(p)
	if wErr == nil && n == len(p) {
		_ = f.file.Close()
		f.file = nextStream
		f.part = nextPart
		f.size = int64(n)
		return n, nil
	}
	if wErr == nil {
		wErr = io.ErrShortWrite
	}
	if n > 0 {
		_ = nextStream.Truncate(0)
		_, _ = nextStream.Seek(0, io.SeekStart)
	}
	_ = nextStream.Close()
	if f.basePath != "" {
		_ = os.Remove(PartPath(f.basePath, nextPart))
	}
	return 0, wErr
}

func (f *File) rollbackLocked(target int64) error {
	if err := f.file.Truncate(target); err != nil {
		return err
	}
	if _, err := f.file.Seek(target, io.SeekStart); err != nil {
		return err
	}
	f.size = target
	return nil
}

func (f *File) Close() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.file == nil {
		return nil
	}
	err := f.file.Close()
	f.file = nil
	return err
}
