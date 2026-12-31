//go:build linux

package hostos

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

func platformVersion() (string, error) {
	system, err := platformSystem()
	return system.Release, err
}

func platformPhysicalMemory() (uint64, error) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	return memTotal(string(raw))
}

func memTotal(meminfo string) (uint64, error) {
	for line := range strings.Lines(meminfo) {
		value, ok := strings.CutPrefix(line, "MemTotal:")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, fmt.Errorf("unexpected MemTotal %q", strings.TrimSpace(value))
		}
		kib, err := strconv.ParseUint(fields[0], 10, 64)
		return kib << 10, err
	}
	return 0, errors.New("the kernel reported no MemTotal")
}
