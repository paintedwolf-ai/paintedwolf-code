//go:build darwin

package sandboxmark

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// markListings bounds a search on a machine that starts processes faster than
// they can be asked.
const markListings = 100

// underMarks finds the processes that marked reports. Asked about a process that
// has ended, the kernel answers as for a sandboxed one that is denied, so an
// answer counts only for a process that a later listing still shows. Listing
// repeats until it shows no process that was not asked before.
//
// A process under a mark is returned even if it has ended since: it can have
// started another that no listing showed, so only a search that finds nobody
// proves that nobody is left.
func underMarks(running func() ([]osprocess.Incarnation, error), marked func(pid int) (bool, error)) ([]osprocess.Incarnation, error) {
	asked := map[osprocess.Incarnation]bool{}
	var found []osprocess.Incarnation
	var unanswered error
	for range markListings {
		processes, err := running()
		if err != nil {
			return found, err
		}
		complete := true
		for _, inc := range processes {
			if asked[inc] {
				continue
			}
			complete = false
			under, err := marked(inc.PID)
			if err != nil {
				unanswered = fmt.Errorf("process %d: %w", inc.PID, err)
				continue
			}
			asked[inc] = true
			if under {
				found = append(found, inc)
			}
		}
		if complete {
			return found, nil
		}
	}
	return found, errors.Join(errors.New("some processes could not be asked for their sandbox mark"), unanswered)
}
