package workspace

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// branchWriters holds the commands started in each branch that has no recovery
// record for them, by their first process. They end with the engine that started
// them, so memory is enough.
var branchWriters = struct {
	sync.Mutex
	started map[string][]osprocess.Incarnation
}{started: map[string][]osprocess.Incarnation{}}

func recordBranchWriter(branchRoot string, pid int) error {
	first, ok := osprocess.IncarnationOf(pid)
	if !ok {
		return fmt.Errorf("process %d started in %s could not be identified", pid, branchRoot)
	}
	branchWriters.Lock()
	defer branchWriters.Unlock()
	writers := slices.DeleteFunc(branchWriters.started[branchRoot], func(earlier osprocess.Incarnation) bool { return !exec.RecordedMayRun(earlier) })
	branchWriters.started[branchRoot] = append(writers, first)
	return nil
}

// endBranchWriters ends every program started in a branch before its folder may
// go. After an error the folder has to stay; the next call tries again.
func endBranchWriters(branchRoot string) error {
	root := filepath.Clean(branchRoot)
	branchWriters.Lock()
	writers := slices.Clone(branchWriters.started[root])
	branchWriters.Unlock()
	ends := make([]error, len(writers))
	var ending sync.WaitGroup
	for i, first := range writers {
		ending.Go(func() { ends[i] = exec.EndRecorded(first) })
	}
	ending.Wait()
	branchWriters.Lock()
	defer branchWriters.Unlock()
	left := slices.DeleteFunc(branchWriters.started[root], func(first osprocess.Incarnation) bool {
		i := slices.Index(writers, first)
		return i >= 0 && ends[i] == nil
	})
	if len(left) == 0 {
		delete(branchWriters.started, root)
	} else {
		branchWriters.started[root] = left
	}
	if err := errors.Join(ends...); err != nil {
		return fmt.Errorf("worker branch %s is still in use: %w", root, err)
	}
	return nil
}
