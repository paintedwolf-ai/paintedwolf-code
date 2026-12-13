package peerproc

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/osprocess"
)

func processExecutable(pid int) (string, error) { return osprocess.ExecutablePath(pid) }

func parentProcess(pid int) (int, error) {
	parent, ok := osprocess.ParentPID(pid)
	if !ok {
		return 0, fmt.Errorf("process %d is not running", pid)
	}
	return parent, nil
}
