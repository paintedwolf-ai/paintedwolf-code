package tools

import (
	"context"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/pathgrant"
)

// ProgramReads holds the places a person allowed one program to read. Its
// commands share it, and it ends with the call that ran the program.
type ProgramReads struct {
	asking chan struct{}

	mu     sync.Mutex
	opened []pathgrant.Path
}

func newProgramReads() *ProgramReads {
	return &ProgramReads{asking: make(chan struct{}, 1)}
}

// Ask waits until no other command of the program has such a question open.
// The caller looks at what was opened meanwhile before it asks its own.
func (r *ProgramReads) Ask(ctx context.Context) (done func(), err error) {
	if r == nil {
		return func() {}, nil
	}
	select {
	case r.asking <- struct{}{}:
		return func() { <-r.asking }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// Open lets the program's later commands read the places the card named.
func (r *ProgramReads) Open(places []pathgrant.Path) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opened = append(r.opened, places...)
}

// AdoptProgramReads adds what the program may read by now to this command and
// reports whether that is more than it had.
func (tc *ToolContext) AdoptProgramReads() bool {
	r := tc.Files.ProgramReads
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	access := slices.Clone(tc.Files.ApprovedFileAccess)
	for _, place := range r.opened {
		if !slices.Contains(access, place) {
			access = append(access, place)
		}
	}
	if len(access) == len(tc.Files.ApprovedFileAccess) {
		return false
	}
	tc.Files.ApprovedFileAccess = access
	return true
}
