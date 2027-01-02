package bgprocess

import (
	"slices"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/projectroot"
)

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
	return slices.ContainsFunc(proc.program.stays, func(stay *ProgramStay) bool {
		return !stay.Ended() && folder.holds(stay.folder)
	})
}

// ProgramStay is the time one process of a program works in a folder. It
// starts before the process does.
type ProgramStay struct {
	folder Folder
	ended  atomic.Bool
}

// NewProgramStay is a stay in folder that lasts until End.
func NewProgramStay(folder Folder) *ProgramStay { return &ProgramStay{folder: folder} }

// End ends the stay. Its process has ended or was never started.
func (s *ProgramStay) End() { s.ended.Store(true) }

// Ended reports whether the stay is over.
func (s *ProgramStay) Ended() bool { return s.ended.Load() }

// EnterFolder admits a process of a running program job to its folder, as
// starting a job there is admitted. Refused, the process must not start.
func (r *Registry) EnterFolder(sessionID, handle string, stay *ProgramStay) error {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return err
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	if !proc.running {
		return ErrProcessNotFound
	}
	if err := r.jobs.admissionLocked(proc, stay.folder); err != nil {
		return err
	}
	proc.program.stays = append(slices.DeleteFunc(proc.program.stays, (*ProgramStay).Ended), stay)
	return nil
}
