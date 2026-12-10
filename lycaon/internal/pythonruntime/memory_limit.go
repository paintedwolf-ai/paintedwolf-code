package pythonruntime

import (
	"bytes"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/policycode"

	"github.com/tetratelabs/wazero/experimental"
)

// wasmPageBytes is the WebAssembly linear-memory page size.
const wasmPageBytes = 65536

// memoryLimitAllocator backs guest linear memory and is the host's enforcement
// point for the memory limit: a growth past the limit latches
// policycode.PythonMemoryLimitExceeded before memory.grow returns its failure to the guest.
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

// checkStaticMemoryLimit refuses a module whose declared or imported memory
// starts above limitPages, since the allocator cannot refuse the initial size.
func checkStaticMemoryLimit(wasmBytes []byte, limitPages uint32) error {
	if len(wasmBytes) < 8 || !bytes.Equal(wasmBytes[:4], []byte{0x00, 0x61, 0x73, 0x6d}) {
		return fmt.Errorf("memory limit check: invalid wasm header")
	}
	for pos := 8; pos < len(wasmBytes); {
		secID := wasmBytes[pos]
		secLen, n, err := readULEB128(wasmBytes[pos+1:])
		if err != nil {
			return fmt.Errorf("memory limit check: section %d length: %w", secID, err)
		}
		start := pos + 1 + n
		if start+int(secLen) > len(wasmBytes) {
			return fmt.Errorf("memory limit check: section %d truncated", secID)
		}
		payload := wasmBytes[start : start+int(secLen)]
		pos = start + int(secLen)
		var minimums []uint32
		switch secID {
		case 2:
			_, minimums, err = scanImports(payload)
		case 5:
			minimums, err = definedMemoryMinimums(payload)
		}
		if err != nil {
			return fmt.Errorf("memory limit check: section %d: %w", secID, err)
		}
		for _, minPages := range minimums {
			if minPages > limitPages {
				return fmt.Errorf("%w: minimum %d pages, limit %d pages", ErrStaticMemoryOverLimit, minPages, limitPages)
			}
		}
	}
	return nil
}

// ErrStaticMemoryOverLimit refuses a module whose initial memory exceeds the limit.
var ErrStaticMemoryOverLimit = errors.New("wasm module memory starts over the memory limit")

func definedMemoryMinimums(payload []byte) ([]uint32, error) {
	count, pos, err := readVectorCount(payload)
	if err != nil {
		return nil, err
	}
	out := make([]uint32, 0, count)
	for i := uint32(0); i < count; i++ {
		minPages, n, err := readLimitsMinimum(payload[pos:])
		if err != nil {
			return nil, err
		}
		out = append(out, minPages)
		pos += n
	}
	return out, nil
}

// readLimitsMinimum reads a limits entry and returns its minimum and length.
func readLimitsMinimum(b []byte) (uint32, int, error) {
	n, err := skipLimits(b)
	if err != nil {
		return 0, 0, err
	}
	_, flagLen, _ := readULEB128(b)
	minPages, _, err := readULEB128(b[flagLen:])
	return minPages, n, err
}
