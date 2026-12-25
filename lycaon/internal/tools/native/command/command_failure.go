package command

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// CommandFailureTracker records repeated failing confined invocations per session.
type CommandFailureTracker struct {
	mu       sync.Mutex
	failures map[string]commandFailureState
}

type commandFailureState struct {
	LastApproach       string
	Count              int
	Source             commandSourceIdentity
	Version            uint64
	Generation         uint64
	ActiveApproach     string
	ActiveSource       commandSourceIdentity
	RecordedGeneration uint64
}

// NewCommandFailureTracker constructs a shared failure tracker for command/verify tools.
func NewCommandFailureTracker() *CommandFailureTracker {
	return &CommandFailureTracker{failures: make(map[string]commandFailureState)}
}

// commandFailureApproachKey includes capability requests and proxy settings
// so a changed boundary counts as a new attempt.
func commandFailureApproachKey(args map[string]any) string {
	cwd, _ := args["cwd"].(string)
	socks, _ := args["socks_proxy"].(bool)
	payload, err := literaljson.Marshal(struct {
		Command    string `json:"command"`
		Cwd        string `json:"cwd,omitempty"`
		SocksProxy bool   `json:"socks_proxy,omitempty"`
		Capability any    `json:"capability_request,omitempty"`
	}{
		Command:    commandsurface.PrimaryCommandLine(args, nil),
		Cwd:        strings.TrimSpace(cwd),
		SocksProxy: socks,
		Capability: args["capability_request"],
	})
	if err != nil {
		return commandsurface.PrimaryCommandLine(args, nil)
	}
	return string(payload)
}

// commandSourceIdentity compares admitted content, not watcher activity or intent.
type commandSourceIdentity struct {
	Revision string
	Root     string
}

func (s commandSourceIdentity) known() bool { return s.Revision != "" && s.Root != "" }

func commandSourceReader(ctx context.Context, tctx tools.ToolContext, root string) func() commandSourceIdentity {
	return failureReader(func() (sourcesnapshot.Snapshot, error) {
		return sourceledger.FailureSourceSnapshot(ctx, tctx.Source.Observations, root)
	}, nil)
}

func failureReader(capture func() (sourcesnapshot.Snapshot, error), share func(commandSourceIdentity)) func() commandSourceIdentity {
	return sync.OnceValue(func() commandSourceIdentity {
		snapshot, err := capture()
		revision, digest := sourceledger.VerificationIdentity(snapshot, err)
		source := commandSourceIdentity{Revision: revision, Root: digest}
		if share != nil && !snapshot.ComparisonOnly {
			share(source)
		}
		return source
	})
}

// commandSourceReaders shares a settled failure capture with a same-root receipt.
// A direct comparison during watcher lag cannot supply verification evidence.
func commandSourceReaders(ctx context.Context, tctx tools.ToolContext, cwd string) (failure, verification func() commandSourceIdentity) {
	root := commandFailureSourceRoot(tctx, cwd)
	receiptRoot := tools.HostWriteRoot(tctx)
	var receipt sync.Once
	var identity commandSourceIdentity
	failure = failureReader(func() (sourcesnapshot.Snapshot, error) {
		return sourceledger.FailureSourceSnapshot(ctx, tctx.Source.Observations, root)
	}, func(source commandSourceIdentity) {
		if root == receiptRoot {
			receipt.Do(func() { identity = source })
		}
	})
	verification = func() commandSourceIdentity {
		receipt.Do(func() { identity = readCommandSource(ctx, tctx, receiptRoot) })
		return identity
	}
	return failure, verification
}

func readCommandSource(ctx context.Context, tc tools.ToolContext, root string) commandSourceIdentity {
	revision, digest := sourceledger.VerificationState(ctx, tc.Source.Observations, root)
	return commandSourceIdentity{Revision: revision, Root: digest}
}

// commandFailureSourceRoot excludes scratch and preserves worker isolation.
func commandFailureSourceRoot(tctx tools.ToolContext, cwd string) string {
	canonical := fspath.CanonicalPath(cwd)
	if scratch := strings.TrimSpace(tctx.Host.SessionScratchDir); scratch != "" && confine.PathAtOrUnder(canonical, fspath.CanonicalPath(scratch)) {
		return ""
	}
	if branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot); branch != "" {
		if confine.PathAtOrUnder(canonical, fspath.CanonicalPath(branch)) {
			return branch
		}
		return ""
	}

	_, root, err := projectroot.ResolveAbs(tctx.Source.Roots, tctx.Source.ActiveRootID, cwd)
	if err != nil {
		return ""
	}
	return root.Path
}

type commandFailureAttempt struct {
	session    string
	approach   string
	generation uint64
	source     commandSourceIdentity
	completed  atomic.Bool
}

// begin compares source only when the next outcome can saturate the streak.
// Snapshot I/O never holds the tracker lock. Concurrent state changes invalidate
// the comparison rather than granting a retry from an obsolete baseline.
func (ft *CommandFailureTracker) begin(sessionID, approach, command string, observe func() commandSourceIdentity) (*commandFailureAttempt, *toolrejection.ToolReject) {
	if ft == nil || approach == "" {
		return nil, nil
	}
	ft.mu.Lock()
	before := ft.failures[sessionID]
	ft.mu.Unlock()
	var current commandSourceIdentity
	if before.LastApproach == approach && before.Count >= 2 && observe != nil {
		current = observe()
	}
	ft.mu.Lock()
	defer ft.mu.Unlock()
	state := ft.failures[sessionID]
	if state.Version != before.Version {
		current = commandSourceIdentity{}
	}
	changed := false
	if state.LastApproach == approach && state.Count >= 3 {
		known := state.Source.known() && current.known()
		if !known || state.Source == current {
			return nil, &toolrejection.ToolReject{Code: policycode.CommandFailureLoop, Data: map[string]any{
				"command": command, "count": state.Count, "failure_source_unchanged": known,
			}}
		}
		changed = true
	}
	if state.ActiveApproach != approach || (changed && state.ActiveSource != current) {
		state.Generation++
		state.ActiveApproach = approach
		state.ActiveSource = current
	}
	state.Version++
	ft.failures[sessionID] = state
	return &commandFailureAttempt{session: sessionID, approach: approach, generation: state.Generation, source: current}, nil
}

// record aggregates one-shot outcomes in completion order within one context.
// A superseded context cannot alter its successor; no completed-ID set is kept.
func (ft *CommandFailureTracker) record(attempt *commandFailureAttempt, ok bool) {
	if ft == nil || attempt == nil || !attempt.completed.CompareAndSwap(false, true) {
		return
	}
	ft.mu.Lock()
	defer ft.mu.Unlock()
	state := ft.failures[attempt.session]
	if state.Generation != attempt.generation {
		return
	}
	if state.RecordedGeneration != attempt.generation {
		state.Count = 0
		state.RecordedGeneration = attempt.generation
	}
	state.Version++
	state.LastApproach = attempt.approach
	state.Count++
	state.Source = attempt.source
	if ok {
		state.LastApproach = ""
		state.Count = 0
		state.Source = commandSourceIdentity{}
	}
	ft.failures[attempt.session] = state
}
