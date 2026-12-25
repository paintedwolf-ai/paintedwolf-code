//go:build linux

package osprocess

import "golang.org/x/sys/unix"

// linuxTicksPerSecond is the kernel's USER_HZ, in which /proc gives start times.
const linuxTicksPerSecond = 100

// StartTime identifies one incarnation of pid in clock ticks since boot.
// A reused pid reports a later start, so equality proves the same process.
func StartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	record, err := readLinuxStat(pid)
	if err != nil || record.StartTime > 1<<63-1 {
		return 0, false
	}
	return int64(record.StartTime), true
}

// StartNow is the start time of a process that starts now.
func StartNow() int64 {
	var now unix.Timespec
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &now) != nil {
		return 0
	}
	return now.Nano() / (1_000_000_000 / linuxTicksPerSecond)
}

// CommandName returns the kernel-recorded executable name of pid.
func CommandName(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	record, err := readLinuxStat(pid)
	if err != nil {
		return "", false
	}
	return record.Command, record.Command != ""
}
