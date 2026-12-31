package command

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
)

// checkSources reads the project source right before and right after each check
// of a program, so that a run is recorded for the version it ran on whatever
// the program writes around it.
type checkSources struct {
	tc     tools.ToolContext
	stated *commandprogram.Checks
	// program is the reading around a program that is a check itself.
	program commandprogram.SourceReading
	mu      sync.Mutex
}

type checkedSource struct {
	sources       *checkSources
	before, after commandSourceIdentity
	start         tools.VerificationStartSnapshot
	ended         bool
}

// read opens the reading of one check.
func (s *checkSources) read(ctx context.Context) commandprogram.SourceReading {
	run := &checkedSource{sources: s}
	// A launch in the check publishes open drafts. Saving them first keeps that
	// from looking like a change the check made.
	if _, err := tools.SaveLaunchDrafts(ctx, s.tc); err == nil {
		run.start = captureVerificationStart(ctx, s.tc)
		run.before = settledCheckSource(ctx, s.tc)
	}
	return run
}

// End reads the source once more, after the check.
func (r *checkedSource) End(ctx context.Context) {
	after := settledCheckSource(ctx, r.sources.tc)
	r.sources.mu.Lock()
	defer r.sources.mu.Unlock()
	r.after, r.ended = after, true
}

// readings lists the readings of the checks that count.
func (s *checkSources) readings() []commandprogram.SourceReading {
	if s.program != nil {
		return []commandprogram.SourceReading{s.program}
	}
	var out []commandprogram.SourceReading
	for _, run := range s.stated.Ran() {
		out = append(out, run.Reading)
	}
	return out
}

// version is the source version every check ran on, unknown when one of them
// could not be read. changed reports that there is no single version.
func (s *checkSources) version() (identity commandSourceIdentity, start tools.VerificationStartSnapshot, changed bool) {
	if s == nil {
		return identity, start, false
	}
	readings := s.readings()
	s.mu.Lock()
	defer s.mu.Unlock()
	unread, first := false, true
	for _, reading := range readings {
		run, ok := reading.(*checkedSource)
		if !ok || !run.ended {
			continue
		}
		if first {
			start, first = run.start, false
		}
		for _, seen := range []commandSourceIdentity{run.before, run.after} {
			switch {
			case !seen.known():
				unread = true
			case !identity.known():
				identity = seen
			case identity != seen:
				changed = true
			}
		}
	}
	if unread || changed {
		identity = commandSourceIdentity{}
	}
	return identity, start, changed
}

func settledCheckSource(ctx context.Context, tc tools.ToolContext) commandSourceIdentity {
	revision, root := sourceledger.SettledVerificationState(ctx, tc.Source.Observations, tools.HostWriteRoot(tc))
	return commandSourceIdentity{Revision: revision, Root: root}
}

func captureVerificationSource(ctx context.Context, tc tools.ToolContext) commandSourceIdentity {
	if !tc.Execution.VerificationCheck {
		return commandSourceIdentity{}
	}
	revision, root := sourceledger.VerificationState(ctx, tc.Source.Observations, tools.HostWriteRoot(tc))
	return commandSourceIdentity{Revision: revision, Root: root}
}

func captureVerificationStart(ctx context.Context, tc tools.ToolContext) tools.VerificationStartSnapshot {
	if !tc.Execution.VerificationCheck {
		return tools.VerificationStartSnapshot{}
	}
	snap, ok := tc.Source.WorkerCoord.(tools.WorkerVerificationStartSnapshotter)
	if !ok || snap == nil {
		return tools.VerificationStartSnapshot{}
	}
	return snap.SnapshotVerificationStart(ctx, tc)
}

func hostcmdVerificationStart(start tools.VerificationStartSnapshot) hostcmd.VerificationStartSnapshot {
	var rootGens map[string]uint64
	if len(start.RootSourceGenerations) > 0 {
		rootGens = make(map[string]uint64, len(start.RootSourceGenerations))
		for k, v := range start.RootSourceGenerations {
			rootGens[k] = v
		}
	}
	var rootEpochs map[string]hostcmd.WatchEpochSnapshot
	if len(start.RootWatchEpochs) > 0 {
		rootEpochs = make(map[string]hostcmd.WatchEpochSnapshot, len(start.RootWatchEpochs))
		for k, ep := range start.RootWatchEpochs {
			rootEpochs[k] = hostcmd.WatchEpochSnapshot{BootID: ep.BootID, Value: ep.Value}
		}
	}
	return hostcmd.VerificationStartSnapshot{
		ScopeSourceGeneration: start.ScopeSourceGeneration,
		RootSourceGenerations: rootGens,
		RootWatchEpochs:       rootEpochs,
	}
}
