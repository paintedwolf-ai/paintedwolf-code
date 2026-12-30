package command

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/tools"
)

type programVerificationSource struct {
	mu              sync.Mutex
	identity        commandSourceIdentity
	capture         func(context.Context) commandSourceIdentity
	startSnap       tools.VerificationStartSnapshot
	captureStartGen func(context.Context) tools.VerificationStartSnapshot
	launched        bool
	mixed           bool
}

func (v *programVerificationSource) observeLaunch(ctx context.Context, published bool) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if published {
		if v.launched {
			// No single source revision covers launches across a publication.
			v.mixed = true
		} else {
			v.identity = v.capture(ctx)
			if v.captureStartGen != nil {
				v.startSnap = v.captureStartGen(ctx)
			}
		}
	}
	v.launched = true
}

func (v *programVerificationSource) result() (commandSourceIdentity, bool) {
	if v == nil {
		return commandSourceIdentity{}, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.mixed {
		return commandSourceIdentity{}, true
	}
	return v.identity, false
}

func (v *programVerificationSource) startSnapshot() tools.VerificationStartSnapshot {
	if v == nil {
		return tools.VerificationStartSnapshot{}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.startSnap
}

func captureVerificationSource(ctx context.Context, tc tools.ToolContext) commandSourceIdentity {
	if !tc.Execution.VerificationCheck {
		return commandSourceIdentity{}
	}
	return readCommandSource(ctx, tc, tools.HostWriteRoot(tc))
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
