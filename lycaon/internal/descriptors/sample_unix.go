//go:build unix

package descriptors

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// ProcessHandleGauge is the runtime gauge name for native process descriptors.
const ProcessHandleGauge = "process_fds"

const watchReservesProcessSlots = WatchEntryDescriptors

func platformLimit(error) Limit { return NoLimit }

// ObserveNative reads the current process handles from the operating system.
func ObserveNative() Observation {
	var limit syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit) != nil {
		return Observation{}
	}
	ceiling := policyCeiling
	if limit.Cur < policyCeiling {
		ceiling = int(limit.Cur)
	}
	ids, ok := countNativeFDs()
	return Observation{limit: ceiling, nativeSoft: uint64(limit.Cur), nativeHard: uint64(limit.Max), Count: len(ids), ids: ids, Available: ok}
}

func countDirectory(path string, classes *[fdClassCount]int) (map[uintptr]struct{}, bool) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, false
	}
	ids := make(map[uintptr]struct{}, len(names))
	for _, name := range names {
		id, err := strconv.Atoi(name)
		if err == nil && id != int(dir.Fd()) {
			ids[uintptr(id)] = struct{}{}
			if classes != nil {
				target, err := os.Readlink(filepath.Join(path, name))
				class := FDClassOther
				if err == nil {
					class = ClassifyFDTarget(target)
				}
				classes[class]++
			}
		}
	}
	return ids, true
}
