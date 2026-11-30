package pythonruntime

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestNativeWASIMemorySpans(t *testing.T) {
	mem := make([]byte, 64)
	if span, ok := memElements(mem, 16, 3, 8); !ok || len(span) != 24 {
		t.Fatalf("valid vector span: len=%d ok=%v", len(span), ok)
	}
	if _, ok := memElements(mem, 16, 7, 8); ok {
		t.Fatal("vector extending beyond memory was accepted")
	}
	if _, ok := memElements(mem, 0, math.MaxUint32, 8); ok {
		t.Fatal("vector byte size outside the ABI was accepted")
	}
}

func TestNativeWASIStringVector(t *testing.T) {
	mem := make([]byte, 24)
	host := nativeWASIHost{}
	items := []string{"zero", "one"}

	if code := host.handleStringVecSizes(mem, items, []uint64{16, 20}); code != wasiErrnoSuccess ||
		binary.LittleEndian.Uint32(mem[16:]) != 2 || binary.LittleEndian.Uint32(mem[20:]) != 9 {
		t.Fatalf("argument count and size fields: result=%d mem=%v", code, mem[16:])
	}
	if code := host.handleStringVecGet(mem, items, []uint64{0, 8}); code != wasiErrnoSuccess {
		t.Fatalf("write argument vector: %d", code)
	}
	if first, second := binary.LittleEndian.Uint32(mem[:4]), binary.LittleEndian.Uint32(mem[4:8]); first != 8 || second != 13 {
		t.Fatalf("argument pointers = %d, %d", first, second)
	}
	if got := string(mem[8:17]); got != "zero\x00one\x00" {
		t.Fatalf("WASI vector data = %q", got)
	}
	if code := host.handleStringVecGet(mem, items, []uint64{0, 16}); code != wasiErrnoFault {
		t.Fatalf("insufficient vector buffer: %d", code)
	}
}

func TestNativeWASIByteCountStaysRepresentable(t *testing.T) {
	total := uint32(math.MaxUint32 - 2)
	if addWASIBytes(&total, -1, 4) || addWASIBytes(&total, 5, 4) || addWASIBytes(&total, 3, 4) {
		t.Fatal("invalid host byte counts were accepted")
	}
	if !addWASIBytes(&total, 2, 4) || total != math.MaxUint32 {
		t.Fatalf("valid bytes did not reach the ABI limit: %d", total)
	}
}
