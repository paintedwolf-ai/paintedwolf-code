//go:build unix

package sourcecatalog

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

type processUsage struct {
	CPUSec     float64
	InBlocks   int64
	OutBlocks  int64
	ReadBytes  int64
	WriteBytes int64
}

func sampleProcessUsage() processUsage {
	var u processUsage
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil {
		u.CPUSec = float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 + float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
		u.InBlocks = int64(ru.Inblock)
		u.OutBlocks = int64(ru.Oublock)
	}
	// On Linux, /proc/self/io reports exact byte-level process I/O.
	if raw, err := os.ReadFile("/proc/self/io"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if after, ok := strings.CutPrefix(line, "read_bytes:"); ok {
				if v, perr := strconv.ParseInt(strings.TrimSpace(after), 10, 64); perr == nil {
					u.ReadBytes = v
				}
			} else if after, ok := strings.CutPrefix(line, "write_bytes:"); ok {
				if v, perr := strconv.ParseInt(strings.TrimSpace(after), 10, 64); perr == nil {
					u.WriteBytes = v
				}
			}
		}
	}
	return u
}
