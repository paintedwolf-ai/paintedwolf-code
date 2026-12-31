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
	sources *checkSources
	// outer is the reading of a check that also judges this one's commands.
	outer         *checkedSource
	first         sync.Once
	before, after commandSourceIdentity
	start         tools.VerificationStartSnapshot
	// drafts reports unsaved text that the checked commands may have read in
	// place of the files. saved reports that the host saved it before the first
	// command, and native that a command of the host, which serves such text, ran.
	drafts, saved, native, ended bool
}

type checkedSourceKey struct{}

// read opens the reading of one check.
func (s *checkSources) read(ctx context.Context) commandprogram.SourceReading {
	run := &checkedSource{sources: s}
	run.outer, _ = ctx.Value(checkedSourceKey{}).(*checkedSource)
	run.drafts = openDrafts(ctx, s.tc)
	run.observe(ctx)
	return run
}

func (r *checkedSource) observe(ctx context.Context) {
	r.start = captureVerificationStart(ctx, r.sources.tc)
	r.before = settledCheckSource(ctx, r.sources.tc)
}

func (r *checkedSource) Judged(ctx context.Context) context.Context {
	return context.WithValue(ctx, checkedSourceKey{}, r)
}

// beginCheckedCommand tells the checks around an admitted command that it is
// about to run. launches marks a command that starts a process.
func beginCheckedCommand(ctx context.Context, launches bool) {
	run, _ := ctx.Value(checkedSourceKey{}).(*checkedSource)
	for ; run != nil; run = run.outer {
		run.first.Do(func() { run.saveDrafts(ctx, launches) })
		if !launches {
			run.sources.mu.Lock()
			run.native = true
			run.sources.mu.Unlock()
		}
	}
}

// saveDrafts saves the open drafts before the first checked command, so that
// the check runs on the files. Ask mode saves nothing, and a caller that may
// not change files has them saved only by a launch, which saves them anyway.
func (r *checkedSource) saveDrafts(ctx context.Context, launches bool) {
	tc := r.sources.tc
	if tc.Source.AskMode || tc.Source.ReadOnly && !launches {
		return
	}
	drafts := openDrafts(ctx, tc)
	left, err := tools.SaveLaunchDrafts(ctx, tc)
	r.sources.mu.Lock()
	defer r.sources.mu.Unlock()
	r.saved = err == nil && len(left.UnsavedDocuments) == 0
	if r.saved && (r.drafts || drafts) {
		// The save is the host's and not a change that the check made.
		r.observe(ctx)
	}
	r.drafts = !r.saved
}

// End reads the source once more, after the check.
func (r *checkedSource) End(ctx context.Context) {
	after, drafts := settledCheckSource(ctx, r.sources.tc), openDrafts(ctx, r.sources.tc)
	r.sources.mu.Lock()
	defer r.sources.mu.Unlock()
	r.after, r.ended = after, true
	r.drafts = r.drafts || drafts && (r.native || !r.saved)
}

// openDrafts reports open unsaved text, also when the host cannot tell.
func openDrafts(ctx context.Context, tc tools.ToolContext) bool {
	open, err := tools.OpenDrafts(ctx, tc)
	return open || err != nil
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
// could not be read or may have run on unsaved text. changed reports that there
// is no single version.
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
		unread = unread || run.drafts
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
