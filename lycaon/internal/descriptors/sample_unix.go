//go:build unix

package descriptors

import "syscall"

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
	ids, byClass, ok := countNativeFDs()
	return Observation{limit: ceiling, nativeSoft: uint64(limit.Cur), nativeHard: uint64(limit.Max), Count: len(ids), ids: ids, ByFDClass: byClass, Available: ok}
}
