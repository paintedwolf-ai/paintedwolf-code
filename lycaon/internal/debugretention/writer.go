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

// File is an append writer that starts a fresh valid segment at its byte cap.
type File struct {
	mu       sync.Mutex
	file     Stream
	size     int64
	maxBytes int64
	broken   error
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
	return &File{file: stream, size: initialSize, maxBytes: maxBytes}, nil
}

// OpenFile opens a capped diagnostic append stream.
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
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- configured capture path
	if err != nil {
		return nil, fmt.Errorf("open debug log: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat debug log: %w", err)
	}
	return NewFile(f, info.Size(), maxBytes)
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
