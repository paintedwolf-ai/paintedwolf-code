package command

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// streamStepBytes is the room a program stream reserves at a time.
const streamStepBytes = 1 << 20

// commandStartBytes is what a command may reserve before its first byte of
// output is kept: a step for each of its streams, and one each for its source
// and its arguments.
const commandStartBytes = 2*streamStepBytes + 2*tooloutput.KeptStepBytes

// sessionOutputResources is what the outputs of one session share: its space on
// disk, and the memory that storing and reading them needs.
type sessionOutputResources struct {
	*toolcontract.ProgramMemory
	space *outputspace.Space
}

func (s *sessionOutputResources) ReserveProgramState(ctx context.Context, n int64) (func(), error) {
	release, err := s.ProgramMemory.ReserveProgramState(ctx, n)
	var limit *toolcontract.ProgramMemoryLimitError
	if errors.As(err, &limit) {
		return nil, &toolcontract.ProgramMemoryLimitError{LimitID: toolcontract.MemoryAccountLimitID(toolcontract.MemoryAccountSessionState), Maximum: limit.Maximum, Observed: limit.Observed}
	}
	return release, err
}

// ReserveSpill admits the working files of a running program.
func (s *sessionOutputResources) ReserveSpill(ctx context.Context, n int64) (func(), error) {
	release, err := s.space.ReserveRunning(ctx, n)
	return release, spaceLimit(err)
}

// ReserveKept admits what an output leaves on disk.
func (s *sessionOutputResources) ReserveKept(ctx context.Context, part tooloutput.KeptPart, n int64) (func(), error) {
	reserve := s.space.ReserveEntry
	if part == tooloutput.KeptText {
		reserve = s.space.ReserveText
	}
	release, err := reserve(ctx, n)
	return release, spaceLimit(err)
}

// outputReleased reports whether a file of the session's output folder made room
// for newer output.
func (s *sessionOutputResources) outputReleased(ctx context.Context, rel string) (bool, error) {
	output, ok := scratch.ParseCommandOutput(rel)
	if !ok {
		return false, nil
	}
	return s.space.Released(ctx, output.ProgramID, output.ExecutionID, output.Stream)
}

func spaceLimit(err error) error {
	var full *outputspace.LimitError
	if errors.As(err, &full) {
		return &toolcontract.ProgramMemoryLimitError{LimitID: toolcontract.MemoryAccountLimitID(toolcontract.MemoryAccountSessionSpill), Maximum: full.Maximum, Observed: full.Observed}
	}
	return err
}

// sessionResources is one session's account; sessions never share a quota, so
// one session's output cannot starve another.
func (r *ProgramRuntime) sessionResources(sessionID string) *sessionOutputResources {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionResourcesLocked(sessionID)
}

func (r *ProgramRuntime) sessionResourcesLocked(sessionID string) *sessionOutputResources {
	if resources, ok := r.resources[sessionID]; ok {
		return resources
	}
	if r.resources == nil {
		r.resources = map[string]*sessionOutputResources{}
	}
	resources := r.newSessionOutputResources(sessionID)
	r.resources[sessionID] = resources
	return resources
}

// newSessionOutputResources sizes a session's output account from the catalog's
// session limits. A catalog without them admits nothing.
func (r *ProgramRuntime) newSessionOutputResources(sessionID string) *sessionOutputResources {
	resources := &sessionOutputResources{space: r.Recorder.OutputSpace(sessionID, outputspace.Limits{})}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	catalog, catalogErr := toolcontract.ReadOnlyLanguageV1()
	if err != nil || catalogErr != nil {
		return resources
	}
	accounts := toolcontract.MemoryAccountLimits(catalog.Language.Limits)
	resources.space = r.Recorder.OutputSpace(sessionID, outputspace.Limits{
		Total:  accounts[toolcontract.MemoryAccountSessionSpill].Maximum,
		Result: languageSpillLimit(catalog.Language),
		Start:  commandStartBytes,
	})
	// Reading one output, screening another and one program's working storage can
	// happen at once.
	limits.Working *= 3
	limits.State = accounts[toolcontract.MemoryAccountSessionState].Maximum
	resources.ProgramMemory, _ = toolcontract.NewProgramMemory(limits)
	return resources
}
