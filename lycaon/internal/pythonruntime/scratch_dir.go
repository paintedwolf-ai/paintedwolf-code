package pythonruntime

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"io"
	"path/filepath"
)

const maxScratchDirAttempts = 64

// scratchDirSeed returns a single 64-bit starting seed for per-invocation
// scratch directory naming. Production defaults (nil or CryptoEntropy) draw
// one random seed from crypto/rand; injected deterministic Entropy uses a
// fixed starting seed without consuming guest WASI random_get bytes.
func scratchDirSeed(entropy Entropy) (uint64, error) {
	if entropy != nil {
		if _, isCrypto := entropy.(CryptoEntropy); !isCrypto {
			return 0, nil
		}
	}
	var buf [8]byte
	if _, err := io.ReadFull(rand.Reader, buf[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(buf[:]), nil
}

func scratchCandidatePath(scratchRoot string, seed, attempt uint64) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], seed+attempt)
	return filepath.Join(scratchRoot, "pw-py-scratch-"+hex.EncodeToString(buf[:]))
}
