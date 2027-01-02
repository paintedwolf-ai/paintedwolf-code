package sourcerelations

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// maxMoveHops bounds how far a chain of recorded moves is followed.
const maxMoveHops = 8

// ledgerLocation is a file's place in the ledger.
type ledgerLocation struct{ rootID, rel string }

// treeKey is how a worker's baseline spells a location.
func (b *rootBinder) treeKey(at ledgerLocation) string {
	return projectroot.DisplayPath(b.cfg.AllRoots, "", at.rootID, at.rel)
}

func (b *rootBinder) treeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := b.cfg.TreeBudget
	if budget == 0 {
		budget = sourceledger.WindowSettleBudget
	}
	return context.WithTimeout(ctx, budget)
}

// awaitTree stops waiting when ctx ends. A filesystem call that stalled cannot be
// interrupted, so it finishes on its own and its result is dropped.
func awaitTree[T any](ctx context.Context, compare func(context.Context) (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := compare(ctx)
		done <- result{value, err}
	}()
	select {
	case got := <-done:
		return got.value, got.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// liveFile reads the file as it is now in the folder the reader works in.
func (b *rootBinder) liveFile(ctx context.Context, at ledgerLocation) (workspacebaseline.Live, error) {
	return awaitTree(ctx, func(context.Context) (workspacebaseline.Live, error) {
		if branch := b.cfg.WorkerTree.BranchRoot; branch != "" {
			return workspacebaseline.LiveInBranch(b.cfg.AllRoots, branch, b.treeKey(at))
		}
		return workspacebaseline.LiveInFolder(b.cfg.Root.Path, at.rel)
	})
}

func (b *rootBinder) comparePath(ctx context.Context, at ledgerLocation) (workspacebaseline.PathComparison, error) {
	return awaitTree(ctx, func(ctx context.Context) (workspacebaseline.PathComparison, error) {
		return b.cfg.History.Tree.TreePathChange(ctx, b.cfg.WorkerTree, b.treeKey(at))
	})
}

// workerDiff compares a worker's file at its start with the file now. answered
// is false when the recorded versions have to answer.
func (b *rootBinder) workerDiff(compare, ctx context.Context, req recordrelations.Request, relPath string, reversed bool, readable func(string) bool) (rows []recordrelations.SourceDiffRow, gaps []recordrelations.Incomplete, answered bool, err error) {
	here := ledgerLocation{b.cfg.Root.ID, relPath}
	live, err := b.comparePath(compare, here)
	before := here
	if err == nil && live.Kind == workspacebaseline.ChangeCreated {
		before, err = b.movedBase(compare, ctx, here, &live, readable)
	}
	if err != nil {
		gaps, err = treeGap(ctx, err, relPath)
		return nil, gaps, true, err
	}
	if live.Absent {
		return nil, nil, true, nil
	}
	if live.Kind == "" {
		return nil, nil, false, nil
	}
	if before.rootID != b.cfg.Root.ID || !readable(before.rel) {
		return nil, []recordrelations.Incomplete{b.withheld()}, true, nil
	}
	if !live.HasBefore || !live.HasAfter {
		return nil, []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: relPath, Count: 1}}, true, nil
	}
	old, now := diffSide{at: before, text: live.Before}, diffSide{at: here, text: live.After}
	if reversed {
		old, now = now, old
	} else if now.versionID, err = b.recordedAs(ctx, relPath, live.After); err != nil {
		return nil, nil, true, err
	}
	rows, gaps, err = b.deliverDiff(ctx, req, relPath, old, now)
	return rows, gaps, true, err
}

// recordedAs is the file's last recorded version if that has this text, so that
// its lines have known authors.
func (b *rootBinder) recordedAs(ctx context.Context, relPath, text string) (string, error) {
	current, err := resolveRecordedFile(ctx, b.cfg.History.Files, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, relPath)
	if isHistoryMissing(err) || err == nil && current.versionID == "" {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	version, err := b.cfg.History.Files.ReadRestorableVersion(ctx, b.cfg.ProjectID, current.versionID)
	if isHistoryMissing(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if recorded, err := version.Text(); err != nil || recorded != text {
		return "", nil
	}
	return current.versionID, nil
}

// movedBase gives a path the start never held the text of what moved there. The
// start at the move's source comes first, since a program may have changed the
// file before the move and the ledger captured it after. A source the start lacks
// leaves absence: the worker made the file. Where the start holds no text, the
// version before the move answers. It returns where the text came from.
func (b *rootBinder) movedBase(compare, ctx context.Context, at ledgerLocation, live *workspacebaseline.PathComparison, readable func(string) bool) (ledgerLocation, error) {
	source, err := b.recordedMoveSource(ctx, at)
	if err != nil || source == at {
		return at, err
	}
	start, err := b.comparePath(compare, source)
	if err != nil {
		return at, err
	}
	switch {
	case start.Absent || start.Kind == workspacebaseline.ChangeCreated:
		return at, nil
	case start.Kind != "" && start.HasBefore:
		live.Before, live.HasBefore = start.Before, true
		return source, nil
	}
	live.Before, live.HasBefore = "", false
	versionID, err := b.resolveDiffSelector(ctx, at.rel, VersionSelectorBaseline, readable)
	if err != nil || versionID == "" {
		if isHistoryMissing(err) {
			err = nil
		}
		return source, err
	}
	version, err := b.cfg.History.Files.ReadRestorableVersion(ctx, b.cfg.ProjectID, versionID)
	if isHistoryMissing(err) {
		return source, nil
	}
	if err != nil {
		return source, err
	}
	if text, err := version.Text(); err == nil {
		live.Before, live.HasBefore = text, true
	}
	return source, nil
}

// recordedMoveSource follows the moves a branch recorded back from a location,
// through the file itself or any directory holding it, to where it began.
func (b *rootBinder) recordedMoveSource(ctx context.Context, at ledgerLocation) (ledgerLocation, error) {
	for range maxMoveHops {
		source, err := b.moveInto(ctx, at)
		if err != nil || source == at {
			return at, err
		}
		at = source
	}
	return at, nil
}

func (b *rootBinder) moveInto(ctx context.Context, at ledgerLocation) (ledgerLocation, error) {
	for held := at.rel; ; held = path.Dir(held) {
		effect, found, err := b.cfg.History.Files.OldestPathEffectAfterOnBranch(ctx, b.cfg.ProjectID, b.cfg.Branch, at.rootID, held, 0)
		if err != nil {
			return at, err
		}
		if found && effect.FromPath != "" && (effect.FromRootID != at.rootID || effect.FromPath != held) {
			return ledgerLocation{effect.FromRootID, effect.FromPath + strings.TrimPrefix(at.rel, held)}, nil
		}
		if !strings.Contains(held, "/") {
			return at, nil
		}
	}
}

// recordedKeys are the places that the effects name, as the baseline spells them.
func (b *rootBinder) recordedKeys(effects []sourceledger.Effect) map[string]bool {
	keys := make(map[string]bool, len(effects))
	for _, effect := range effects {
		keys[b.treeKey(ledgerLocation{effect.RootID, effect.Path})] = true
		if effect.FromPath != "" {
			keys[b.treeKey(ledgerLocation{effect.FromRootID, effect.FromPath})] = true
		}
	}
	return keys
}

// coveredByMoves returns the deleted and created paths a recorded move explains:
// they map through it and the bytes are the baseline's. Anything else keeps its
// row, so a generated file is never hidden.
func (b *rootBinder) coveredByMoves(ctx context.Context, effects []sourceledger.Effect, changes []workspacebaseline.Change, recorded map[string]bool) (map[string]bool, error) {
	created := make(map[string]bool, len(changes))
	for _, change := range changes {
		if change.Kind == workspacebaseline.ChangeCreated && !recorded[change.Path] {
			created[change.Path] = true
		}
	}
	var candidates []workspacebaseline.PathMove
	for _, change := range changes {
		if change.Kind != workspacebaseline.ChangeDeleted || recorded[change.Path] {
			continue
		}
		if to := b.throughMoves(effects, change.Path); to != change.Path && created[to] {
			candidates = append(candidates, workspacebaseline.PathMove{From: change.Path, To: to})
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	unchanged, err := awaitTree(ctx, func(ctx context.Context) (map[workspacebaseline.PathMove]bool, error) {
		return b.cfg.History.Tree.TreeMovesUnchanged(ctx, b.cfg.WorkerTree, candidates)
	})
	if err != nil {
		return nil, err
	}
	covered := make(map[string]bool, 2*len(unchanged))
	for move, same := range unchanged {
		if same {
			covered[move.From], covered[move.To] = true, true
		}
	}
	return covered, nil
}

// throughMoves follows a baseline key through the recorded moves. Effects arrive
// newest first.
func (b *rootBinder) throughMoves(effects []sourceledger.Effect, at string) string {
	for i := len(effects) - 1; i >= 0; i-- {
		effect := effects[i]
		if effect.FromPath == "" {
			continue
		}
		from, to := b.treeKey(ledgerLocation{effect.FromRootID, effect.FromPath}), b.treeKey(ledgerLocation{effect.RootID, effect.Path})
		if at == from {
			at = to
		} else if rest, ok := strings.CutPrefix(at, from+"/"); ok {
			at = to + "/" + rest
		}
	}
	return at
}

// treeGap reports a folder that could not be looked at. A cancelled statement
// fails instead; deadline exceeded reports budget; any other failure reports
// ledger_unavailable on subject.
func treeGap(ctx context.Context, err error, subject string) ([]recordrelations.Incomplete, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return []recordrelations.Incomplete{{Reason: recordrelations.ReasonBudget, Subject: subject, Count: 1}}, nil
	}
	return []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: subject, Count: 1}}, nil
}
