package docext

import (
	"bufio"
	"bytes"
	"math"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// applyWorkerMemoryLimit caps the memory the worker writes to. Linux counts
// reserved address space against RLIMIT_AS, including the executable's own
// mapping and the runtime's arena reservations, so that limit fails a worker
// before it parses anything; RLIMIT_DATA counts private writable memory as it
// is committed, like the Windows job limit. Adding the worker's pre-parse
// VmData baseline keeps the parser's own allocation budget intact even when
// test instrumentation (such as -race) maps large private runtime regions
// before parsing begins.
func applyWorkerMemoryLimit(limit int64) {
	if limit <= 0 {
		return
	}
	value := effectiveWorkerDataLimit(currentProcessDataBytes(), uint64(limit))
	var inherited unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_DATA, &inherited) == nil {
		value = min(value, inherited.Cur)
	}
	_ = unix.Setrlimit(unix.RLIMIT_DATA, &unix.Rlimit{Cur: value, Max: value})
}

func effectiveWorkerDataLimit(baseline, limit uint64) uint64 {
	if baseline > math.MaxUint64-limit {
		return math.MaxUint64
	}
	return baseline + limit
}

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
