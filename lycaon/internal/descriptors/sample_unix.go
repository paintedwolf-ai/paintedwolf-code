//go:build unix

package descriptors

import "syscall"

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
