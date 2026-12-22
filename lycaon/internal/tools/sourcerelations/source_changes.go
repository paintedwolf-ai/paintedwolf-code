package sourcerelations

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

const sourceChangesDefaultLimit = 10000

func (b *rootBinder) readSourceChanges(ctx context.Context, req recordrelations.Request) ([]recordrelations.SourceChangesRow, error) {
	b.settleWait(ctx)
	pathFilter, _ := req.Equal["path"].(string)
	epochFilter, _ := req.Equal["epoch"].(string)

	effects, epoch, err := b.loadRootEffects(ctx)
	if err != nil {
		return nil, err
	}
	gitTransitions := b.loadGitTransitions(ctx, effects)

	rows := make([]recordrelations.SourceChangesRow, 0, len(effects))
	for _, eff := range effects {
		if eff.RootID != b.cfg.Root.ID {
			continue
		}
		if pathFilter != "" && eff.Path != pathFilter {
			continue
		}
		effEpoch := eff.Epoch
		if effEpoch == "" {
			effEpoch = epoch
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
				gitFromCommit = optString(shortSHA(tr.FromCommit))
				gitToCommit = optString(shortSHA(tr.ToCommit))
				gitDetail = optString(tr.Detail)
			}
		}

		parentRel := eff.Path
		if eff.FromPath != "" {
			parentRel = eff.FromPath
		}
		versionPath := b.retainedVersionPath(ctx, eff.AfterVersionID, eff.AfterVersionID, eff.Path)
		parentVersionPath := b.retainedVersionPath(ctx, eff.BeforeVersionID, eff.BeforeVersionID, parentRel)

		rows = append(rows, recordrelations.SourceChangesRow{
			Seq:               eff.Ordinal,
			Epoch:             effEpoch,
			RootID:            optString(eff.RootID),
			Path:              eff.Path,
			Actor:             actor,
			EffectKind:        string(eff.Op),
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
			VersionID:         optString(eff.AfterVersionID),
			ParentVersionID:   optString(eff.BeforeVersionID),
			VersionPath:       versionPath,
			ParentVersionPath: parentVersionPath,
			WorkerID:          optString(eff.JobID),
			Timestamp:         eff.TS.UTC().Format(StampTimeLayout),
		})
	}
	return rows, nil
}

func (b *rootBinder) loadRootEffects(ctx context.Context) ([]sourceledger.Effect, string, error) {
	if qr, ok := b.cfg.History.Files.(RootEffectsReader); ok {
		snap, err := qr.QueryRootEffects(ctx, b.cfg.ProjectID, b.cfg.Branch, b.cfg.Root.ID, "", 0, sourceChangesDefaultLimit)
		if isHistoryMissing(err) {
			return nil, "", nil
		}
		if err != nil {
			return nil, "", fmt.Errorf("source_changes query: %w", err)
		}
		return snap.Effects, snap.Epoch, nil
	}
	rootBranches := map[string]sourcebranch.ID{b.cfg.Root.ID: b.cfg.Branch}
	effects, err := b.cfg.History.Files.EffectsBetweenOnBranch(ctx, b.cfg.ProjectID, rootBranches, 0, 0, sourceFilesEffectCap)
	if isHistoryMissing(err) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("source_changes effects: %w", err)
	}
	// EffectsBetweenOnBranch returns newest-first; reverse to ascending seq order.
	for i, j := 0, len(effects)-1; i < j; i, j = i+1, j-1 {
		effects[i], effects[j] = effects[j], effects[i]
	}
	return effects, "", nil
}

func (b *rootBinder) loadGitTransitions(ctx context.Context, effects []sourceledger.Effect) map[string]sourceledger.GitTransition {
	if b.cfg.History.Git == nil {
		return nil
	}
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
	if len(ids) == 0 {
		return nil
	}
	tr, err := b.cfg.History.Git.GitTransitionsByIDs(ctx, ids)
	if err != nil {
		return nil
	}
	return tr
}
