package sourcerelations

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

// GitTransitionLoadError reports a failure to load required git transition
// attribution referenced by one or more source_changes effects.
type GitTransitionLoadError struct {
	TransitionIDs []string
	Err           error
}

func (e *GitTransitionLoadError) Error() string {
	return fmt.Sprintf("source_changes git transitions (%d referenced): %v", len(e.TransitionIDs), e.Err)
}

func (e *GitTransitionLoadError) Unwrap() error { return e.Err }

// SourceChangesSnapshot carries the authoritative snapshot revision (Epoch, Ordinal)
// together with the ordered source_changes rows read from that single snapshot.
type SourceChangesSnapshot struct {
	Epoch   string
	Ordinal int64
	Rows    []recordrelations.SourceChangesRow
	Gaps    []recordrelations.Incomplete
}

func (b *rootBinder) readSourceChanges(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceChangesRow, []recordrelations.Incomplete, error) {
	var rowJobs []string
	rows, gaps, err := readWithWindowGaps(ctx, b, func(view *rootBinder) ([]recordrelations.SourceChangesRow, []recordrelations.Incomplete, error) {
		snap, err := view.readSourceChangesSnapshot(ctx, req, &rowJobs)
		if err != nil {
			return nil, nil, err
		}
		return snap.Rows, snap.Gaps, nil
	}, nil)
	if err != nil {
		return nil, nil, err
	}
	if req.Reads("worker_id") && len(rowJobs) > 0 {
		workers, err := b.workerRecordsByJob(ctx, rowJobs)
		if err != nil {
			return nil, nil, err
		}
		for i, jobID := range rowJobs {
			if i < len(rows) && jobID != "" {
				rows[i].WorkerId = optString(workers[jobID])
			}
		}
	}
	return rows, gaps, nil
}

func (b *rootBinder) readSourceChangesSnapshot(ctx context.Context, req recordrelations.Request, rowJobs *[]string) (SourceChangesSnapshot, error) {
	pathFilter, _ := req.Equal["path"].(string)
	epochFilter, _ := req.Equal["epoch"].(string)

	readable, err := b.cfg.Readable(ctx)
	if err != nil {
		return SourceChangesSnapshot{}, err
	}
	if pathFilter != "" && !readable(pathFilter) {
		return SourceChangesSnapshot{Gaps: []recordrelations.Incomplete{b.withheld()}}, nil
	}
	snap, err := b.loadRootEffects(ctx, pathFilter)
	if isHistoryMissing(err) {
		return SourceChangesSnapshot{Gaps: []recordrelations.Incomplete{unrecorded(b.label())}}, nil
	}
	if err != nil {
		return SourceChangesSnapshot{}, fmt.Errorf("source_changes query: %w", err)
	}
	var gaps []recordrelations.Incomplete
	if pathFilter != "" && len(snap.Effects) == 0 {
		if gaps, err = b.pathGap(ctx, pathFilter); err != nil {
			return SourceChangesSnapshot{}, err
		}
	}
	// Preserve ordinary SQL filter semantics: a WHERE epoch = '<other>' predicate
	// returns zero rows without failing the query when the snapshot epoch differs.
	if epochFilter != "" && snap.Epoch != "" && epochFilter != snap.Epoch {
		return SourceChangesSnapshot{Epoch: snap.Epoch, Ordinal: snap.Ordinal, Gaps: gaps}, nil
	}
	gitTransitions, err := b.loadGitTransitions(ctx, snap.Effects)
	if err != nil {
		return SourceChangesSnapshot{}, err
	}

	var named []string
	for _, eff := range snap.Effects {
		if req.Reads("version_path") {
			named = append(named, eff.AfterVersionID)
		}
		if req.Reads("parent_version_path") {
			named = append(named, eff.BeforeVersionID)
		}
	}
	stored, err := b.storedVersions(ctx, named)
	if err != nil {
		return SourceChangesSnapshot{}, err
	}

	hidden := false
	rows := make([]recordrelations.SourceChangesRow, 0, len(snap.Effects))
	for _, eff := range snap.Effects {
		if eff.RootID != b.cfg.Root.ID {
			continue
		}
		if pathFilter != "" && eff.Path != pathFilter {
			continue
		}
		if !readable(eff.Path) || eff.FromPath != "" && !readable(eff.FromPath) {
			hidden = true
			continue
		}
		effEpoch := eff.Epoch
		if effEpoch == "" {
			effEpoch = snap.Epoch
		}
		if epochFilter != "" && effEpoch != epochFilter {
			continue
		}
		actor := string(eff.ActorClassFor(b.cfg.SessionID))
		detail := eff.ActorDisplay(b.cfg.SessionID)
		changeClass := sourceledger.DeriveChangeClass(eff.Op, eff.EntryKind, eff.ChangeClass)

		var gitKind, gitFromRef, gitToRef, gitFromCommit, gitToCommit, gitDetail *string
		if eff.GitTransitionID != "" {
			if tr, ok := gitTransitions[eff.GitTransitionID]; ok {
				gitKind = optString(tr.Kind)
				gitFromRef = optString(tr.FromRef)
				gitToRef = optString(tr.ToRef)
				gitFromCommit = optString(tr.FromCommit)
				gitToCommit = optString(tr.ToCommit)
				gitDetail = optString(tr.Detail)
			}
		}

		parentRel := eff.Path
		if eff.FromPath != "" {
			parentRel = eff.FromPath
		}
		rows = append(rows, recordrelations.SourceChangesRow{
			Seq:               eff.Ordinal,
			Epoch:             effEpoch,
			RootId:            optString(eff.RootID),
			Path:              eff.Path,
			Actor:             actor,
			EffectKind:        eff.Op,
			ChangeClass:       changeClass,
			Detail:            optString(detail),
			Turn:              optInt64(eff.AuthoredTurn()),
			Tool:              optString(eff.ToolName),
			Cause:             optString(eff.Cause),
			FromPath:          optString(eff.FromPath),
			GitKind:           gitKind,
			GitFromRef:        gitFromRef,
			GitToRef:          gitToRef,
			GitFromCommit:     gitFromCommit,
			GitToCommit:       gitToCommit,
			GitDetail:         gitDetail,
			DuringYourCommand: flag(eff.DuringCommandOf(b.cfg.SessionID)),
			VersionId:         optString(eff.AfterVersionID),
			ParentVersionId:   optString(eff.BeforeVersionID),
			VersionPath:       b.storedVersionPath(stored, eff.AfterVersionID, eff.AfterVersionID, eff.Path),
			ParentVersionPath: b.storedVersionPath(stored, eff.BeforeVersionID, eff.BeforeVersionID, parentRel),
			Timestamp:         eff.TS.UTC().Format(StampTimeLayout),
		})
		if rowJobs != nil {
			*rowJobs = append(*rowJobs, eff.JobID)
		}
	}
	if hidden {
		gaps = append(gaps, b.withheld())
	}
	return SourceChangesSnapshot{Epoch: snap.Epoch, Ordinal: snap.Ordinal, Rows: rows, Gaps: gaps}, nil
}

// workerRecordsByJob maps each effect's round to its worker, the id every other
// relation joins on.
func (b *rootBinder) workerRecordsByJob(ctx context.Context, rowJobs []string) (map[string]string, error) {
	var jobs []string
	for _, jobID := range rowJobs {
		if jobID != "" && !slices.Contains(jobs, jobID) {
			jobs = append(jobs, jobID)
		}
	}
	if len(jobs) == 0 || b.cfg.WorkerRecords == nil {
		return nil, nil
	}
	workers, err := b.cfg.WorkerRecords(ctx, jobs)
	if err != nil {
		return nil, fmt.Errorf("source_changes workers: %w", err)
	}
	return workers, nil
}

// loadRootEffects reads the full retained range for this root from one snapshot.
func (b *rootBinder) loadRootEffects(ctx context.Context, pathFilter string) (sourceledger.RootEffectsSnapshot, error) {
	return b.cfg.History.Files.QueryRootEffects(ctx, sourceledger.RootEffectsQuery{
		ProjectID: b.cfg.ProjectID,
		Branch:    b.cfg.Branch,
		RootID:    b.cfg.Root.ID,
		Path:      pathFilter,
	})
}

func (b *rootBinder) loadGitTransitions(ctx context.Context, effects []sourceledger.Effect) (map[string]sourceledger.GitTransition, error) {
	seen := make(map[string]struct{}, 4)
	var ids []string
	for _, eff := range effects {
		if eff.GitTransitionID == "" {
			continue
		}
		if _, ok := seen[eff.GitTransitionID]; ok {
			continue
		}
		seen[eff.GitTransitionID] = struct{}{}
		ids = append(ids, eff.GitTransitionID)
	}
	// Valid absent transition: no effect in the snapshot references a git transition.
	if len(ids) == 0 {
		return nil, nil
	}
	if b.cfg.History.Git == nil {
		return nil, &GitTransitionLoadError{
			TransitionIDs: ids,
			Err:           errors.New("git transition reader not configured"),
		}
	}
	tr, err := b.cfg.History.Git.GitTransitionsByIDs(ctx, ids)
	if err != nil {
		return nil, &GitTransitionLoadError{
			TransitionIDs: ids,
			Err:           err,
		}
	}
	return tr, nil
}

func flag(set bool) int64 {
	if set {
		return 1
	}
	return 0
}
