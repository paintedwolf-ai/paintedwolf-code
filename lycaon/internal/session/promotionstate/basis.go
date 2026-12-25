package promotionstate

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// basis identifies what an answer about a chat's results rests on: the results,
// and the project's files and folders where they land. It reads no file.
type basis struct {
	sum [sha256.Size]byte
	// proves reports that two equal ones mean that nothing changed. Without it,
	// something may have that they do not show.
	proves bool
}

func basisOf(o Open, plan overlayplan.Plan, landing Landing) basis {
	identity := sha256.New()
	at := basis{proves: true}
	began, seen := time.Now(), map[string]bool{}
	for _, entry := range plan.Entries {
		task := o.Task(entry.JobID)
		line, err := o.Lineage.Of(entry.JobID)
		_, stored := o.Stored[entry.JobID]
		at.proves = at.proves && err == nil && stored && o.Lineage.CheckpointOf(entry.JobID) != ""
		_, _ = fmt.Fprintf(identity, "result %q %v %q %q %q %+v %q %v %v %+v %v\n", entry.JobID, settlementOf(*task).settled, task.Status,
			task.MergeStatus, task.WorkspaceRoot, o.Results[entry.JobID], entry.Reason, entry.Promotable, line.Checkpoints, line.Obstacle, err)
		_, _ = fmt.Fprintf(identity, "stored %q reviewed %q\n", o.Lineage.CheckpointOf(entry.JobID), landing.Reviewed(entry.JobID))
		roots := o.Roots[entry.JobID]
		for _, path := range entry.Paths {
			in := slices.IndexFunc(roots, func(root projectroot.RootRef) bool { return root.ID == path.RootID && root.Path != "" })
			if in < 0 {
				at.proves = false
				_, _ = fmt.Fprintf(identity, "path %q %q\n", path.RootID, path.Rel)
				continue
			}
			root := filepath.Clean(roots[in].Path)
			for file := filepath.Join(root, filepath.FromSlash(path.Rel)); len(file) > len(root) && !seen[file]; file = filepath.Dir(file) {
				seen[file] = true
				at.proves = observe(identity, file, began) && at.proves
			}
		}
	}
	identity.Sum(at.sum[:0])
	return at
}

// observe adds what is at a path. It reports whether a later change there shows.
func observe(identity io.Writer, path string, now time.Time) bool {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		_, _ = fmt.Fprintf(identity, "nothing at %q\n", path)
		return true
	}
	if err != nil {
		_, _ = fmt.Fprintf(identity, "unreadable %q\n", path)
		return false
	}
	observed := fspath.ObserveFile(info)
	_, _ = fmt.Fprintf(identity, "at %q %v %+v\n", path, info.Mode(), observed)
	return observed.SettledBy(now)
}
