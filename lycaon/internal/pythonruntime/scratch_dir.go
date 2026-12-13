package pythonruntime

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// createFixedWidthScratchDir creates a per-invocation scratch directory with a
// constant-width hex suffix so deterministic runs receive identical TMPDIR
// path lengths across invocations.
func createFixedWidthScratchDir(scratchRoot string) (string, error) {
	var buf [8]byte
	for range 32 {
		if _, err := rand.Read(buf[:]); err != nil {
			return "", err
		}
		candidate := filepath.Join(scratchRoot, "pw-py-scratch-"+hex.EncodeToString(buf[:]))
		if err := os.Mkdir(candidate, 0o700); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", err
		}
		return candidate, nil
	}
	return "", fmt.Errorf("exhausted scratch dir candidates in %s", scratchRoot)
}
