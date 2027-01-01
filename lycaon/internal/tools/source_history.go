package tools

import (
	"context"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// OffersSourceHistory reports whether this turn's plan can resolve source_history,
// so rejection copy names it only to an agent that can call it. A profile can
// hold a tool the turn's surface leaves out.
func OffersSourceHistory(tc ToolContext) bool {
	return tc.Turn.TurnToolPlan.Addressable("source_history")
}

// SourceHistory supplies independent read services to a tool invocation.
type SourceHistory struct {
	Files      SourceFileHistory
	Comparison SourceComparison
	Git        SourceGitHistory
	Authorship sourceledger.AuthorshipReader
	// Reads is optional; without it no answer says whether a file changed since
	// the session read it.
	Reads DeliveredSourceReader
	// Windows is optional; without it nothing waits for a window to settle.
	Windows SourceWindowReader
	// Tree is optional; without it a worker's overview says it could not compare
	// the branch with its baseline.
	Tree SourceTreeReader
}

// ErrReadViewUnsupported reports that a SourceFileHistory cannot open a
// consistent read view.
var ErrReadViewUnsupported = errors.New("source history does not support read views")

// SourceReadViewOpener opens one consistent read view over the ledger.
type SourceReadViewOpener interface {
	OpenReadView(ctx context.Context) (*sourceledger.ReadView, error)
}

// OpenReadView returns a copy of h pinned to one consistent read view of the
// ledger, together with a close function. It fails if h.Files cannot open a
// read view.
func (h SourceHistory) OpenReadView(ctx context.Context) (SourceHistory, func() error, error) {
	noop := func() error { return nil }
	if custom, ok := h.Files.(interface {
		OpenSourceHistoryView(context.Context, SourceHistory) (SourceHistory, func() error, error)
	}); ok {
		return custom.OpenSourceHistoryView(ctx, h)
	}
	opener, ok := h.Files.(SourceReadViewOpener)
	if !ok {
		return SourceHistory{}, noop, ErrReadViewUnsupported
	}
	rv, err := opener.OpenReadView(ctx)
	if err != nil {
		return SourceHistory{}, noop, err
	}
	out := h
	out.Files = rv.History
	if _, isLedger := h.Comparison.(*sourceledger.Comparisons); isLedger {
		out.Comparison = rv.Comparisons
	}
	if _, isLedger := h.Git.(*sourceledger.Git); isLedger {
		out.Git = rv.Git
	}
	return out, rv.Close, nil
}

// SourceTree names a worker branch and the manifest sealed when its leg began.
type SourceTree struct {
	BaselinePath, BranchRoot string
	Roots                    []projectroot.RootRef
}

// SourceTreeReader compares a worker branch with its baseline, as promotion will.
type SourceTreeReader interface {
	TreeChanges(context.Context, SourceTree) ([]workspacebaseline.Change, error)
	TreePathChange(ctx context.Context, tree SourceTree, path string) (workspacebaseline.PathComparison, error)
	// TreeMovesUnchanged names the moves whose live content is the baseline's.
	TreeMovesUnchanged(ctx context.Context, tree SourceTree, moves []workspacebaseline.PathMove) (map[workspacebaseline.PathMove]bool, error)
}

// DeliveredSourceReader finds what a session last read of a file.
type DeliveredSourceReader interface {
	LastDeliveredSource(ctx context.Context, sessionID, rootID, path string) (toolcontract.SourcePin, bool, error)
	// DeliveredSourcePaths names the files in one folder that the session read.
	DeliveredSourcePaths(ctx context.Context, sessionID, rootID, folder string) ([]string, error)
}

// SourceWindowReader lists a session's command windows that have not settled.
type SourceWindowReader interface {
	OpenSessionWindows(projectID, sessionID string) []sourceledger.SessionWindow
}

// AwaitClosingWindows waits for windows whose process has ended, never for a
// running one, until they settle or the budget passes.
func AwaitClosingWindows(ctx context.Context, windows []sourceledger.SessionWindow, budget time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for _, window := range windows {
		if !window.Closing {
			continue
		}
		select {
		case <-window.Settled:
		case <-ctx.Done():
			return
		}
	}
}

type SourceFileHistory interface {
	ResolveHead(context.Context, string, sourcebranch.ID, string, string) (sourceledger.BranchHead, error)
	SessionActivityFloor(context.Context, string, string) (int64, bool, error)
	QueryFileEffects(context.Context, string, sourcebranch.ID, string, int64, int64, int) (sourceledger.FileEffectsResult, error)
	QueryAttribution(context.Context, string, sourcebranch.ID, string, string) (sourceledger.AttributionResult, error)
	// VersionAttribution reports false when the authors of a version's lines
	// are not recorded.
	VersionAttribution(ctx context.Context, projectID, versionID string) (sourceledger.AttributionResult, bool, error)
	PresentFiles(ctx context.Context, projectID string, branch sourcebranch.ID, rootID string) ([]string, error)
	StoredVersions(ctx context.Context, projectID string, versionIDs []string) (map[string]sourceledger.StoredVersion, error)
	ReadRestorableVersion(context.Context, string, string) (sourceledger.RestorableVersion, error)
	QueryFileVersions(context.Context, string, string, int, int64) (sourceledger.FileVersionsResult, error)
	// SessionPathsUnder names the files in one folder that a session changed.
	SessionPathsUnder(ctx context.Context, projectID, sessionID string, branch sourcebranch.ID, rootID, folder string) ([]string, error)
	ResolveHeadByFile(context.Context, string, sourcebranch.ID, string) (sourceledger.BranchHead, error)
	ResolveDeletedPath(context.Context, string, sourcebranch.ID, string, string) (sourceledger.DeletedPath, error)
	EffectsForBriefClass(ctx context.Context, projectID, viewerSessionID string, duringCommand bool, afterOrdinal, throughOrdinal int64, limit int) ([]sourceledger.Effect, error)
	EffectsBetweenOnBranch(context.Context, string, map[string]sourcebranch.ID, int64, int64, int) ([]sourceledger.Effect, error)
	OldestFileEffectAfterOnBranch(context.Context, string, sourcebranch.ID, string, int64) (sourceledger.FileEffectBounds, bool, error)
	// QueryRootEffects reads one root's retained effects from one snapshot.
	QueryRootEffects(context.Context, sourceledger.RootEffectsQuery) (sourceledger.RootEffectsSnapshot, error)
	// IsVersionVisibleOnBranch reports whether a version belongs to the branch or to what it started from.
	IsVersionVisibleOnBranch(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, relPath, versionID, baselinePath, branchRoot string, roots []projectroot.RootRef) (bool, error)
	OldestPathEffectAfterOnBranch(context.Context, string, sourcebranch.ID, string, string, int64) (sourceledger.FileEffectBounds, bool, error)
}

type SourceComparison interface {
	CompareVersions(context.Context, string, string) (sourceledger.Comparison, error)
	CompareVersionPair(context.Context, string, string, string) (sourceledger.Comparison, error)
}

type SourceGitHistory interface {
	GitTransitionsByIDs(context.Context, []string) (map[string]sourceledger.GitTransition, error)
	GitTransitionsBetween(context.Context, string, int64, int64, int) ([]sourceledger.GitTransition, error)
}

type SourceGitMutations interface {
	GitMutationContext(context.Context, string, []sourceledger.RootSpec, sourceledger.Contributor) context.Context
}
