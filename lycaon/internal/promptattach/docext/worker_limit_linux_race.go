//go:build linux && race

package docext

import (
	"bufio"
	"bytes"
	"math"
	"os"
	"strconv"
	"strings"
)

// Instrumented -race builds add the pre-parse VmData baseline so TSan's
// private runtime mappings do not exhaust the parser's RLIMIT_DATA budget.
func workerDataBaselineBytes() uint64 { return currentProcessDataBytes() }

func currentProcessDataBytes() uint64 {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	return parseProcStatusVmData(raw)
}

func parseProcStatusVmData(status []byte) uint64 {
	scanner := bufio.NewScanner(bytes.NewReader(status))
	for scanner.Scan() {
		line := scanner.Text()
		rest, ok := strings.CutPrefix(line, "VmData:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0
		}
		kib, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || kib > math.MaxUint64/1024 {
			return 0
		}
		return kib * 1024
	}
	return 0
}
