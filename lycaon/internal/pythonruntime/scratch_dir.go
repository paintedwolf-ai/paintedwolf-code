package pythonruntime

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"io"
	"path/filepath"
)

const maxScratchDirAttempts = 64

type scratchDirSeeder interface {
	ScratchDirSeed() uint64
}

// scratchDirSeed returns a single 64-bit starting seed for per-invocation
// scratch directory naming. Callers that explicitly implement
// ScratchDirSeed() uint64 opt into deterministic naming without consuming
// guest WASI random_get bytes; all other callers draw one random seed from
// crypto/rand.
func scratchDirSeed(entropy Entropy) (uint64, error) {
	if seeder, ok := entropy.(scratchDirSeeder); ok {
		return seeder.ScratchDirSeed(), nil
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
