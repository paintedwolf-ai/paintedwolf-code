//go:build !unix

package pythonruntime

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type scratchLease struct {
	dirPath string
}

func createLeasedScratchDir(scratchRoot string) (*scratchLease, error) {
	scratchRoot = strings.TrimSpace(scratchRoot)
	if scratchRoot == "" {
		scratchRoot = os.TempDir()
	}
	if err := os.MkdirAll(scratchRoot, 0o700); err != nil {
		return nil, err
	}
	var buf [8]byte
	for range 32 {
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, fmt.Errorf("create per-invocation scratch dir: %w", err)
		}
		candidate := filepath.Join(scratchRoot, "pw-py-scratch-"+hex.EncodeToString(buf[:]))
		if err := os.Mkdir(candidate, 0o700); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, fmt.Errorf("create per-invocation scratch dir: %w", err)
		}
		return &scratchLease{dirPath: candidate}, nil
	}
	return nil, fmt.Errorf("create per-invocation scratch dir: exhausted candidates in %s", scratchRoot)
}

func (l *scratchLease) Dir() string {
	if l == nil {
		return ""
	}
	return l.dirPath
}

func (l *scratchLease) Release() {
	if l == nil || l.dirPath == "" {
		return
	}
	_ = os.RemoveAll(l.dirPath)
	l.dirPath = ""
}

// On platforms without OS-held advisory flock leases, never treat a potentially
// live invocation directory as abandoned.
func cleanupStaleScratchPlatform(string) (int, error) {
	return 0, nil
}
