//go:build linux && race

package docext

import "testing"

func TestParseProcStatusVmData(t *testing.T) {
	sample := []byte("Name:\tpromptattach.test\nVmSize:\t 2559324 kB\nVmData:\t  517060 kB\nVmStk:\t     132 kB\n")
	if got, want := parseProcStatusVmData(sample), uint64(517060)*1024; got != want {
		t.Fatalf("parseProcStatusVmData = %d, want %d", got, want)
	}
	if got := parseProcStatusVmData([]byte("VmSize:\t100 kB\n")); got != 0 {
		t.Fatalf("missing VmData = %d, want 0", got)
	}
	if got := parseProcStatusVmData([]byte("VmData:\tnotanumber kB\n")); got != 0 {
		t.Fatalf("invalid VmData = %d, want 0", got)
	}
	if got := currentProcessDataBytes(); got == 0 {
		t.Fatal("currentProcessDataBytes = 0 on Linux, want > 0")
	}
}
