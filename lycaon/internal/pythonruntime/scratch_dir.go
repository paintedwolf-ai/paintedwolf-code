package pythonruntime

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"path/filepath"
)

const maxScratchDirAttempts = 64

// scratchDirSeed starts the names of one invocation's scratch candidates.
func scratchDirSeed() uint64 {
	var buf [8]byte
	_, _ = rand.Read(buf[:]) // never fails: it stops the process instead
	return binary.BigEndian.Uint64(buf[:])
}

func scratchCandidatePath(scratchRoot string, seed, attempt uint64) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], seed+attempt)
	return filepath.Join(scratchRoot, "pw-py-scratch-"+hex.EncodeToString(buf[:]))
}
