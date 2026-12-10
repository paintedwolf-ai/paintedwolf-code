package pythonruntime

import (
	"errors"
	"slices"
	"testing"
)

// Sections whose entries cover every import kind and both limits forms. Each
// declares one memory minimum above the limit used below.
func memoryLimitSections() map[byte][]byte {
	entry := func(kind byte, desc ...byte) []byte {
		return slices.Concat(wasmString("m"), wasmString("f"), []byte{kind}, desc)
	}
	imports := slices.Concat([]byte{0x04},
		entry(0x00, 0x00),
		entry(0x01, 0x70, 0x01, 0x01, 0x02),
		entry(0x02, 0x01, 0x03, 0x05),
		entry(0x03, 0x7f, 0x00),
	)
	memories := []byte{0x02, 0x00, 0x01, 0x01, 0x03, 0x06}
	return map[byte][]byte{2: imports, 5: memories}
}

func moduleWithSection(id byte, payload []byte) []byte {
	return slices.Concat([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}, wasmSection(id, payload))
}

func TestStaticMemoryLimitParsesEveryEntryAndRefusesEveryTruncation(t *testing.T) {
	for id, payload := range memoryLimitSections() {
		if err := checkStaticMemoryLimit(moduleWithSection(id, payload), 3); err != nil {
			t.Fatalf("section %d within limit: %v", id, err)
		}
		if err := checkStaticMemoryLimit(moduleWithSection(id, payload), 2); !errors.Is(err, ErrStaticMemoryOverLimit) {
			t.Fatalf("section %d over limit: err = %v", id, err)
		}
		for cut := 1; cut < len(payload); cut++ {
			if err := checkStaticMemoryLimit(moduleWithSection(id, payload[:cut]), 3); err == nil {
				t.Fatalf("section %d cut at %d of %d: accepted", id, cut, len(payload))
			}
		}
		// A count larger than the bytes that follow is refused before any
		// entry is read.
		overlong := slices.Concat(encodeULEB128(^uint32(0)), payload[1:])
		if err := checkStaticMemoryLimit(moduleWithSection(id, overlong), 3); !errors.Is(err, errTruncatedSection) {
			t.Fatalf("section %d overlong count: err = %v", id, err)
		}
	}
}
