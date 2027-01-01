//go:build linux

package osprocess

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

// ParentPID is the kernel-recorded parent of pid.
func ParentPID(pid int) (int, bool) {
	if pid <= 0 {
		return 0, false
	}
	record, err := readLinuxStat(pid)
	if err != nil {
		return 0, false
	}
	return record.ParentPID, true
}
