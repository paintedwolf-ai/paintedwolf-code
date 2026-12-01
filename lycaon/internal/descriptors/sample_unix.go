//go:build unix

package descriptors

import (
	"os"
	"strconv"
	"syscall"
)

func platformLimit(error) Limit { return NoLimit }
func nativeSample() observation {
	var limit syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit) != nil {
		return observation{}
	}
	ceiling := policyCeiling
	if limit.Cur < uint64(ceiling) {
		ceiling = int(limit.Cur)
	}
	ids, ok := countNativeFDs()
	return observation{limit: ceiling, nativeSoft: uint64(limit.Cur), nativeHard: uint64(limit.Max), count: len(ids), ids: ids, ok: ok}
}

func countDirectory(path string) (map[uintptr]struct{}, bool) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, false
	}
	ids := make(map[uintptr]struct{}, len(names))
	for _, name := range names {
		id, err := strconv.Atoi(name)
		if err == nil && id != int(dir.Fd()) {
			ids[uintptr(id)] = struct{}{}
		}
	}
	return ids, true
}
