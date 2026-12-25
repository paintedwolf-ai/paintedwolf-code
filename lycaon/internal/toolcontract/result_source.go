package toolcontract

import (
	"fmt"
	"slices"
)

// ResultSource is what a read-only mode's result depends on besides its words
// and its input. A run can be repeated on a change only if every operation in
// it has a source whose changes the host is told of.
type ResultSource string

const (
	// ResultFromFiles is the paths the operation announces as it reads them,
	// or none.
	ResultFromFiles ResultSource = "files"
	// ResultFromProgram is the paths a program of the project opens. Whether it
	// also uses the time or chance is not known.
	ResultFromProgram ResultSource = "program"
	// ResultFromRepository is a repository's objects, refs, index and files.
	ResultFromRepository ResultSource = "repository"
	// ResultFromRecords is the app's own records.
	ResultFromRecords ResultSource = "records"
	// ResultFromChild is the command the operation runs.
	ResultFromChild ResultSource = "child"
	// ResultFromHost is the time, the environment, the processes, or anything
	// else that changes without the host being told.
	ResultFromHost ResultSource = "host"
)

var resultSources = []ResultSource{ResultFromFiles, ResultFromProgram, ResultFromRepository, ResultFromRecords, ResultFromChild, ResultFromHost}

// ResultSource returns what the result of a bound form of this mode depends on.
func (r EffectRequirement) ResultSource(facts ModeFacts) ResultSource {
	if conditionsHold(r.HostResultWhen, facts) {
		return ResultFromHost
	}
	return r.ResultFrom
}

// validateResultSource makes every mode that may only read say where its
// result comes from, and no other mode.
func (r EffectRequirement) validateResultSource() error {
	child := commandEffectBit(CommandReadOnly)
	effects, err := r.CommandEffects(&child)
	if err != nil {
		return err
	}
	if effects != child {
		if r.ResultFrom != "" || len(r.HostResultWhen) > 0 {
			return fmt.Errorf("mode %q declares a result source but does more than read", r.Mode)
		}
		return nil
	}
	if !slices.Contains(resultSources, r.ResultFrom) {
		return fmt.Errorf("read-only mode %q declares result source %q; want one of %q", r.Mode, r.ResultFrom, resultSources)
	}
	return nil
}
