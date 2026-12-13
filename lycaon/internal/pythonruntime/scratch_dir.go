package pythonruntime

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// createFixedWidthScratchDir creates a per-invocation scratch directory with a
// constant-width hex suffix derived from the runtime's configured entropy
// source so deterministic invocations receive identical TMPDIR paths.
func createFixedWidthScratchDir(scratchRoot string, entropy Entropy) (string, error) {
	var reader io.Reader = rand.Reader
	if entropy != nil {
		if r := entropy.Reader(); r != nil {
			reader = r
		}
	}
	var buf [8]byte
	for attempt := uint64(0); attempt < 64; attempt++ {
		if _, err := io.ReadFull(reader, buf[:]); err != nil {
			return "", err
		}
		if attempt > 0 {
			v := binary.BigEndian.Uint64(buf[:]) + attempt
			binary.BigEndian.PutUint64(buf[:], v)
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
