//go:build !paintedwolf_release

package pythonruntime

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/tetratelabs/wazero/experimental"
)

// wasmPageBytes is the WebAssembly linear-memory page size.
const wasmPageBytes = 65536

// memoryLimitAllocator backs guest linear memory and is the host's enforcement
// point for the memory limit: a growth past the limit latches
// StopMemoryLimitExceeded before memory.grow returns its failure to the guest.
type memoryLimitAllocator struct {
	limitBytes uint64
	latch      *StopLatch
}

func (a memoryLimitAllocator) Allocate(_, _ uint64) experimental.LinearMemory {
	return &limitedLinearMemory{limitBytes: a.limitBytes, latch: a.latch}
}

type limitedLinearMemory struct {
	buf        []byte
	limitBytes uint64
	latch      *StopLatch
}

func (m *limitedLinearMemory) Reallocate(size uint64) []byte {
	if size > m.limitBytes {
		m.latch.Trigger(TerminalStop{
			Code:   policycode.PythonMemoryLimitExceeded,
			Reason: fmt.Sprintf("guest memory growth to %d bytes exceeds the %d byte limit", size, m.limitBytes),
		})
		return nil
	}
	if size <= uint64(cap(m.buf)) {
		m.buf = m.buf[:size]
		return m.buf
	}
	grown := make([]byte, size, min(max(size, 2*uint64(cap(m.buf))), m.limitBytes))
	copy(grown, m.buf)
	m.buf = grown
	return m.buf
}

func (m *limitedLinearMemory) Free() { m.buf = nil }
