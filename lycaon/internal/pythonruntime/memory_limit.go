package pythonruntime

import (
	"bytes"
	"errors"
	"fmt"
)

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
