//go:build !unix

package pythonruntime

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

type scratchLease struct {
	dirPath string
}

func createLeasedScratchDir(scratchRoot string, entropy Entropy) (*scratchLease, error) {
	scratchRoot = strings.TrimSpace(scratchRoot)
	if scratchRoot == "" {
		scratchRoot = os.TempDir()
	}
	if err := os.MkdirAll(scratchRoot, 0o700); err != nil {
		return nil, err
	}
	seed, err := scratchDirSeed(entropy)
	if err != nil {
		return nil, fmt.Errorf("seed per-invocation scratch dir: %w", err)
	}
	for attempt := uint64(0); attempt < maxScratchDirAttempts; attempt++ {
		invScratch := scratchCandidatePath(scratchRoot, seed, attempt)
		if err := os.Mkdir(invScratch, 0o700); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, fmt.Errorf("create per-invocation scratch dir: %w", err)
		}
		return &scratchLease{dirPath: invScratch}, nil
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
