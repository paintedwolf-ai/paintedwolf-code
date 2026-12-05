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
// is committed, like the Windows job limit. Ordinary builds apply the exact
// configured limit; -race builds add the pre-parse VmData baseline so TSan's
// runtime mappings do not exhaust the parser budget. Any inherited lower hard
// limit is preserved rather than failing with EPERM. A lower inherited soft
// limit is also respected.
func applyWorkerMemoryLimit(limit int64) error {
	if limit <= 0 {
		return nil
	}
	var current unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_DATA, &current); err != nil {
		return err
	}
	value := effectiveWorkerDataLimit(workerDataBaselineBytes(), uint64(limit), min(current.Cur, current.Max))
	return unix.Setrlimit(unix.RLIMIT_DATA, &unix.Rlimit{Cur: value, Max: value})
}

func effectiveWorkerDataLimit(baseline, limit, inheritedCeiling uint64) uint64 {
	target := limit
	if baseline > math.MaxUint64-limit {
		target = math.MaxUint64
	} else {
		target = baseline + limit
	}
	if inheritedCeiling != unix.RLIM_INFINITY && target > inheritedCeiling {
		return inheritedCeiling
	}
	return target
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
