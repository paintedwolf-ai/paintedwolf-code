package bgprocess

import "github.com/lycaon/lycaon/internal/projectroot"

// Folder is an attached folder, or the place in one where a command works. A
// folder keeps its RootID when it moves, and a command keeps the Dir it began in.
type Folder struct {
	RootID string
	Dir    string
}

func (f Folder) isZero() bool { return f == Folder{} }

func (f Folder) holds(place Folder) bool {
	if f.RootID != "" && f.RootID == place.RootID {
		return true
	}
	return f.Dir != "" && place.Dir != "" && projectroot.PathWithinRoot(f.Dir, place.Dir)
}

// worksInLocked reports whether a job, or a stage its program has running,
// works in folder. Every job works in the zero folder.
func (r *processTable) worksInLocked(proc *Process, folder Folder) bool {
	if folder.isZero() || folder.holds(Folder{RootID: proc.rootID, Dir: r.workDirs[proc.Handle]}) {
		return true
	}
	for _, place := range proc.program.places {
		if folder.holds(*place) {
			return true
		}
	}
	return false
}
