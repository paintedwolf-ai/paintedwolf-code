//go:build windows

package fseffect

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// HeldSocketParent pins socket parent and bound identity on Windows.
type HeldSocketParent struct {
	mu       sync.Mutex
	sockPath string
	sockInfo os.FileInfo
	closed   bool
}

// OpenSocketParent validates the parent directory and refuses any pre-existing occupant.
func OpenSocketParent(sockPath string) (*HeldSocketParent, error) {
	parentDir := filepath.Dir(sockPath)
	pInfo, err := os.Lstat(parentDir)
	if err != nil {
		return nil, fmt.Errorf("stat socket parent %s: %w", parentDir, err)
	}
	if pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.IsDir() {
		return nil, fmt.Errorf("socket parent %q must be a real directory", parentDir)
	}
	if _, err := os.Lstat(sockPath); err == nil {
		return nil, fmt.Errorf("socket path %q already exists: %w", sockPath, os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat socket path %s: %w", sockPath, err)
	}
	return &HeldSocketParent{sockPath: sockPath}, nil
}

// RecordBound captures the bound socket identity.
func (h *HeldSocketParent) RecordBound() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	info, err := os.Lstat(h.sockPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("bound path %q is not a socket", h.sockPath)
	}
	h.sockInfo = info
	return nil
}

// RemoveOwned removes the socket only when it still matches the bound identity.
func (h *HeldSocketParent) RemoveOwned() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.sockInfo == nil {
		return nil
	}
	cur, err := os.Lstat(h.sockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if cur.Mode()&os.ModeSocket == 0 || !os.SameFile(h.sockInfo, cur) {
		return nil
	}
	return os.Remove(h.sockPath)
}

// Close marks the held socket parent closed.
func (h *HeldSocketParent) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	return nil
}
