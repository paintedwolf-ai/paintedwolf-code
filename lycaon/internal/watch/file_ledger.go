package watch

import (
	"context"
	"errors"
	"fmt"
	"maps"

	awaitstore "github.com/lycaon/lycaon/internal/await"
)

const ledgerPageSize = 256

var errLedgerCoverage = errors.New("file change ledger exceeded the observation budget")

// Hold the upper bound fixed while paging. Each selector advances only through
// the range it examined, independent of other branches, roots and alternatives.
func queryNewLedgerEffects(s *Store, ctx context.Context, watchID string, owner Owner, grant WatchRootGrant, selector awaitstore.Condition, after, through int64) ([]ledgerEffectRow, error) {
	var selected []ledgerEffectRow
	for after < through {
		page, err := ledgerPage(ctx, s, owner.ProjectID, grant, after, through)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		for _, row := range page {
			after = row.Ordinal
			target := row.RootID == grant.RootID && selectorMatchesRelPath(row.Path, selector.Path, selector.Glob)
			from := row.FromPath != "" && row.FromRootID == grant.RootID && selectorMatchesRelPath(row.FromPath, selector.Path, selector.Glob)
			if !target && !from {
				continue
			}
			if len(selected) == MaxReconcileFiles {
				return nil, errLedgerCoverage
			}
			if !target {
				row.Path, row.Op, row.AfterSHA = row.FromPath, "delete", ""
			}
			if !from || !target {
				row.FromPath = ""
			}
			if target && !from && row.Op == "rename" {
				row.Op = "create"
			}
			row.ActorClass, row.IsOwn, err = classifyEffectRow(s, ctx, watchID, owner, row)
			if err != nil {
				return nil, err
			}
			selected = append(selected, row)
		}
		if len(page) < ledgerPageSize {
			break
		}
	}
	return selected, nil
}

func ledgerPage(ctx context.Context, s *Store, projectID string, grant WatchRootGrant, after, through int64) ([]ledgerEffectRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT e.id,e.ordinal,o.branch_id,e.root_id,e.path,e.from_root_id,e.from_path,e.op,
        COALESCE(b.content_sha256,''),COALESCE(v.content_sha256,''),o.cause
        FROM source_effects e JOIN source_operations o ON o.id=e.operation_id
        LEFT JOIN source_versions b ON b.id=e.before_version_id
        LEFT JOIN source_versions v ON v.id=e.after_version_id
        WHERE e.project_id=? AND e.ordinal>? AND e.ordinal<=?
          AND o.branch_id=? AND (e.root_id=? OR e.from_root_id=?)
        ORDER BY e.ordinal LIMIT ?`, projectID, after, through, grant.BranchID, grant.RootID, grant.RootID, ledgerPageSize)
	if err != nil {
		return nil, fmt.Errorf("read watch ledger: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var page []ledgerEffectRow
	for rows.Next() {
		var r ledgerEffectRow
		if err := rows.Scan(&r.EffectID, &r.Ordinal, &r.BranchID, &r.RootID, &r.Path, &r.FromRootID, &r.FromPath, &r.Op,
			&r.BeforeSHA, &r.AfterSHA, &r.Cause); err != nil {
			return nil, err
		}
		page = append(page, r)
	}
	return page, rows.Err()
}

func applyLedgerEffect(manifest map[string]string, effect ledgerEffectRow) {
	if effect.FromPath != "" {
		delete(manifest, effect.FromPath)
	}
	if effect.Op == "delete" {
		delete(manifest, effect.Path)
		return
	}
	manifest[effect.Path] = "sha256:" + effect.AfterSHA
}

// After a cold start, reverse selected effects on a copy of the disk scan.
// Only a full digest match proves these effects explain the changed files.
// Otherwise the caller must account for an unattributed change as well.
func recoverManifest(current map[string]string, effects []ledgerEffectRow, persisted string) map[string]string {
	before := maps.Clone(current)
	for i := len(effects) - 1; i >= 0; i-- {
		effect := effects[i]
		delete(before, effect.Path)
		if effect.Op == "create" {
			continue
		}
		name := effect.Path
		if effect.FromPath != "" {
			name = effect.FromPath
		}
		if effect.BeforeSHA == "" {
			return nil
		}
		before[name] = "sha256:" + effect.BeforeSHA
	}
	if encodePersistedManifest(before) != persisted {
		return nil
	}
	return before
}
