package peerproc

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"github.com/lycaon/lycaon/internal/osprocess"
)

func processExecutable(pid int) (string, error) {
	return os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
}

func parentProcess(pid int) (int, error) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	record, err := osprocess.ParseLinuxStat(raw)
	if err != nil {
		return 0, err
	}
	if record.PID != pid {
		return 0, errors.New("process record names a different pid")
	}
	return record.ParentPID, nil
}
