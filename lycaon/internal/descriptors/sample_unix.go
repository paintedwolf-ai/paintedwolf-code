//go:build unix

package descriptors

import (
	"os"
	"strconv"
	"syscall"
)

func platformLimit(error) Limit { return NoLimit }
func nativeSample() (int, int, bool) {
	var limit syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit) != nil {
		return 0, 0, false
	}
	ceiling := policyCeiling
	if limit.Cur < uint64(ceiling) {
		ceiling = int(limit.Cur)
	}
	n, ok := countNativeFDs()
	return ceiling, n, ok
}

func countDirectory(path string) (int, bool) {
	dir, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return 0, false
	}
	count := 0
	for _, name := range names {
		id, err := strconv.Atoi(name)
		if err == nil && id != int(dir.Fd()) {
			count++
		}
	}
	return count, true
}
