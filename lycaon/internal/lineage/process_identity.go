package lineage

import "github.com/lycaon/lycaon/internal/osprocess"

// ProcessIdentity distinguishes a holder from a later reuse of its numeric PID.
// It is an observed process fact, never a grant or a cached lineage proof.
type ProcessIdentity struct {
	PID     int
	Started int64
}

// processIdentity answers os.ErrProcessDone only for a process that is proven to
// have ended.
func processIdentity(pid int) (ProcessIdentity, error) {
	inc, err := osprocess.Identify(pid)
	return ProcessIdentity{PID: pid, Started: inc.Start}, err
}

// Current requires positive kernel evidence of the same process incarnation.
func (p ProcessIdentity) Current() bool {
	current, err := processIdentity(p.PID)
	return err == nil && current == p
}
