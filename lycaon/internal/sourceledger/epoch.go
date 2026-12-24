package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// Closed set of change classes carried on source_changes rows for file_change parity.
//
// Upstream boundary note:
//   - Agent permission changes through chmodAgentPath record ChangeClassPermissionChange
//     on the single effect row they already write.
//   - Symlink replacements (updating an existing link's target or replacing an entry
//     with a symlink) record ChangeClassSymlinkReplace on the single effect row; creating
//     a brand-new symlink records ChangeClassCreate and renaming a symlink records
//     ChangeClassRename.
//   - External filesystem reconciliation (sourcesnapshot) tracks file content digests and
//     link targets rather than POSIX mode bits, so external-only chmod without content
//     change has no upstream snapshot transition and is not fabricated as a synthetic row.
const (
	ChangeClassEdit             = "edit"
	ChangeClassCreate           = "create"
	ChangeClassDelete           = "delete"
	ChangeClassRename           = "rename"
	ChangeClassSymlinkReplace   = "symlink_replace"
	ChangeClassPermissionChange = "permission_change"
)

// DeriveChangeClass resolves the closed change_class value for a ledger effect.
// Explicit parity classes recorded by the mutation owner (such as permission_change
// or symlink_replace) take precedence. Without an explicit class, only an in-place
// write on an existing symlink maps to symlink_replace; link creation and link rename
// stay create and rename.
func DeriveChangeClass(op api.SourceChangeOp, entryKind, explicit string) string {
	switch strings.TrimSpace(explicit) {
	case ChangeClassEdit, ChangeClassCreate, ChangeClassDelete, ChangeClassRename,
		ChangeClassSymlinkReplace, ChangeClassPermissionChange:
		return strings.TrimSpace(explicit)
	}
	if entryKind == EntryKindLink && op == api.SourceChangeOpWrite {
		return ChangeClassSymlinkReplace
	}
	switch op {
	case api.SourceChangeOpCreate:
		return ChangeClassCreate
	case api.SourceChangeOpDelete:
		return ChangeClassDelete
	case api.SourceChangeOpRename:
		return ChangeClassRename
	case api.SourceChangeOpWrite:
		return ChangeClassEdit
	default:
		return ChangeClassEdit
	}
}

// RootEffectsQuery configures a single-snapshot read of root effects.
type RootEffectsQuery struct {
	ProjectID string
	Branch    sourcebranch.ID
	RootID    string
	// Path, when non-empty, narrows the snapshot query to effects at that path.
	Path string
	// HeldEpoch, when non-empty, is compared by equality against the project's
	// current epoch before filtering by AfterSeq.
	HeldEpoch string
	AfterSeq  int64
	// PageSize bounds one explicit page when > 0. When <= 0, QueryRootEffects
	// pages through the entire retained range within the single read transaction
	// so no retained match is silently dropped.
	PageSize int
}

// RootEffectsSnapshot is a single-transaction read of the project's opaque
// source-history epoch, current ordinal revision, and ordered effects for one root.
type RootEffectsSnapshot struct {
	Epoch        string
	Ordinal      int64
	Effects      []Effect
	HasMore      bool
	NextAfterSeq int64
}

// ResetCursorError reports that a caller's held epoch does not match the
// project's current source-history epoch. Epochs are opaque and compared only
// for equality, never ordered.
type ResetCursorError struct {
	HeldEpoch    string
	CurrentEpoch string
}

func (e *ResetCursorError) Error() string {
	return fmt.Sprintf("source history epoch reset: held %q, current %q", e.HeldEpoch, e.CurrentEpoch)
}

const rootEffectsInternalPageSize = 2000

// ensureProjectEpochTx returns the project's opaque source-history epoch inside
// the active write transaction, minting a new UUID when none is set yet.
func ensureProjectEpochTx(ctx context.Context, tx *sql.Tx, projectID string) (string, error) {
	var epoch string
	err := tx.QueryRowContext(ctx, `SELECT source_history_epoch FROM projects WHERE id = ?`, projectID).Scan(&epoch)
	if err != nil {
		return "", fmt.Errorf("read project source_history_epoch: %w", err)
	}
	if epoch != "" {
		return epoch, nil
	}
	epoch = uuid.NewString()
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET source_history_epoch = ? WHERE id = ?`, epoch, projectID); err != nil {
		return "", fmt.Errorf("init project source_history_epoch: %w", err)
	}
	return epoch, nil
}

func ensureProjectEpochQuery(ctx context.Context, q *db.Queries, cache *TxBatchCache, projectID string) (string, error) {
	if cache != nil {
		if ep, ok := cache.projectEpoch[projectID]; ok && ep != "" {
			return ep, nil
		}
		if cache.tx != nil {
			ep, err := ensureProjectEpochTx(ctx, cache.tx, projectID)
			if err != nil {
				return "", err
			}
			if cache.projectEpoch == nil {
				cache.projectEpoch = make(map[string]string)
			}
			cache.projectEpoch[projectID] = ep
			return ep, nil
		}
	}
	return ensureProjectEpochDB(ctx, q, projectID)
}

// ResetSourceHistory resets a project's source-history ordinal to 0, clears
// prior-epoch effects, and mints a new opaque epoch unequal to the previous one.
func (s *Store) ResetSourceHistory(ctx context.Context, projectID string) (string, error) {
	return s.resetSourceHistory(ctx, projectID, "")
}

func (s *Store) resetSourceHistory(ctx context.Context, projectID, requestedEpoch string) (string, error) {
	if s == nil || s.sqlDB == nil {
		return "", fmt.Errorf("ledger not configured")
	}
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	var oldEpoch string
	if err := tx.QueryRowContext(ctx, `SELECT source_history_epoch FROM projects WHERE id = ?`, projectID).Scan(&oldEpoch); err != nil {
		return "", fmt.Errorf("read current source_history_epoch: %w", err)
	}
	newEpoch := strings.TrimSpace(requestedEpoch)
	if newEpoch == "" || newEpoch == oldEpoch {
		for {
			newEpoch = uuid.NewString()
			if newEpoch != oldEpoch {
				break
			}
		}
	}
	// Clear project source-history tables in foreign-key order so resetting
	// source_history_ordinal to 0 starts a clean new epoch without colliding
	// with prior-epoch source_versions.seq or source_effects.ordinal values.
	for _, stmt := range []string{
		`DELETE FROM source_line_attr WHERE project_id = ?`,
		`DELETE FROM source_agent_presentations WHERE project_id = ?`,
		`DELETE FROM source_head_entries WHERE project_id = ?`,
		`DELETE FROM source_effects WHERE project_id = ?`,
		`DELETE FROM source_versions WHERE project_id = ?`,
		`DELETE FROM source_files WHERE project_id = ?`,
		`DELETE FROM source_directories WHERE project_id = ?`,
		`DELETE FROM source_checkpoints WHERE project_id = ?`,
		`DELETE FROM source_operations WHERE project_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, projectID); err != nil {
			return "", fmt.Errorf("clear source history on reset (%s): %w", stmt, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET source_history_epoch = ?, source_history_ordinal = 0 WHERE id = ?`, newEpoch, projectID); err != nil {
		return "", fmt.Errorf("reset project source history epoch: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return newEpoch, nil
}

// QueryRootEffects reads the project's (epoch, ordinal) revision and ordered
// source_effects for one root and branch within a single read transaction snapshot.
// When q.HeldEpoch is non-empty and unequal to the current epoch, it returns
// *ResetCursorError before filtering by q.AfterSeq.
// When q.PageSize <= 0, it pages through the entire retained range within that
// same snapshot so no retained row is truncated.
func (s *History) QueryRootEffects(ctx context.Context, q RootEffectsQuery) (RootEffectsSnapshot, error) {
	if s == nil || s.sqlDB == nil {
		return RootEffectsSnapshot{}, fmt.Errorf("ledger not configured")
	}
	tx, err := s.sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RootEffectsSnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var snap RootEffectsSnapshot
	err = tx.QueryRowContext(ctx, `SELECT source_history_epoch, source_history_ordinal FROM projects WHERE id = ?`, q.ProjectID).
		Scan(&snap.Epoch, &snap.Ordinal)
	if errors.Is(err, sql.ErrNoRows) {
		return RootEffectsSnapshot{}, ErrHistoryNotFound
	}
	if err != nil {
		return RootEffectsSnapshot{}, fmt.Errorf("read source history snapshot revision: %w", err)
	}
	if q.HeldEpoch != "" && q.HeldEpoch != snap.Epoch {
		return snap, &ResetCursorError{HeldEpoch: q.HeldEpoch, CurrentEpoch: snap.Epoch}
	}

	singlePage := q.PageSize > 0
	pageLimit := q.PageSize
	if !singlePage {
		pageLimit = rootEffectsInternalPageSize
	}
	cursor := q.AfterSeq
	for {
		fetchLimit := pageLimit
		if singlePage {
			fetchLimit = pageLimit + 1
		}
		batch, err := queryRootEffectsPageTx(ctx, tx, q.ProjectID, q.RootID, q.Branch.String(), q.Path, snap.Epoch, cursor, fetchLimit)
		if err != nil {
			return RootEffectsSnapshot{}, err
		}
		if singlePage {
			if len(batch) > pageLimit {
				snap.HasMore = true
				batch = batch[:pageLimit]
			}
			snap.Effects = batch
			if len(batch) > 0 {
				snap.NextAfterSeq = batch[len(batch)-1].Ordinal
			}
			break
		}
		snap.Effects = append(snap.Effects, batch...)
		if len(batch) < pageLimit {
			break
		}
		cursor = batch[len(batch)-1].Ordinal
	}
	if len(snap.Effects) > 0 {
		if err := s.walk.hydrateEffectAuthors(ctx, q.ProjectID, snap.Effects); err != nil {
			return RootEffectsSnapshot{}, err
		}
	}
	return snap, nil
}

func queryRootEffectsPageTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID, rootID, branchID, pathFilter, fallbackEpoch string,
	afterSeq int64,
	limit int,
) ([]Effect, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if pathFilter != "" {
		rows, err = tx.QueryContext(ctx, `
			SELECT
				e.id, e.project_id, e.operation_id, e.file_id,
				COALESCE(e.before_version_id, ''), e.after_version_id,
				e.root_id, e.path, e.from_root_id, e.from_path,
				e.op, e.entry_kind, e.ordinal, e.epoch, e.change_class, e.created_ts,
				o.branch_id, o.origin, o.cause, o.actor_label,
				o.session_id, o.job_id, o.turn, o.tool_call_id, o.tool_name,
				o.batch_id, o.capture_quality,
				COALESCE(o.git_transition_id, ''), COALESCE(o.command_window_id, '')
			FROM source_effects e
			JOIN source_operations o ON o.id = e.operation_id
			WHERE e.project_id = ?
			  AND e.root_id = ?
			  AND o.branch_id = ?
			  AND e.path = ?
			  AND e.ordinal > ?
			ORDER BY e.ordinal ASC
			LIMIT ?
		`, projectID, rootID, branchID, pathFilter, afterSeq, limit)
	} else {
		rows, err = tx.QueryContext(ctx, `
			SELECT
				e.id, e.project_id, e.operation_id, e.file_id,
				COALESCE(e.before_version_id, ''), e.after_version_id,
				e.root_id, e.path, e.from_root_id, e.from_path,
				e.op, e.entry_kind, e.ordinal, e.epoch, e.change_class, e.created_ts,
				o.branch_id, o.origin, o.cause, o.actor_label,
				o.session_id, o.job_id, o.turn, o.tool_call_id, o.tool_name,
				o.batch_id, o.capture_quality,
				COALESCE(o.git_transition_id, ''), COALESCE(o.command_window_id, '')
			FROM source_effects e
			JOIN source_operations o ON o.id = e.operation_id
			WHERE e.project_id = ?
			  AND e.root_id = ?
			  AND o.branch_id = ?
			  AND e.ordinal > ?
			ORDER BY e.ordinal ASC
			LIMIT ?
		`, projectID, rootID, branchID, afterSeq, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("query root source effects: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Effect
	for rows.Next() {
		var (
			id, projID, opID, fileID                                     string
			beforeVID, afterVID, rID, p, fromRootID, fromPath            string
			op, entryKind, epoch, changeClass, createdTS                 string
			ordinal                                                      int64
			bID, origin, cause, actorLabel                               string
			sessionID, jobID, toolCallID, toolName, batchID, captureQual string
			gitTransitionID, commandWindowID                             string
			turn                                                         int64
		)
		if err := rows.Scan(
			&id, &projID, &opID, &fileID,
			&beforeVID, &afterVID,
			&rID, &p, &fromRootID, &fromPath,
			&op, &entryKind, &ordinal, &epoch, &changeClass, &createdTS,
			&bID, &origin, &cause, &actorLabel,
			&sessionID, &jobID, &turn, &toolCallID, &toolName,
			&batchID, &captureQual,
			&gitTransitionID, &commandWindowID,
		); err != nil {
			return nil, err
		}
		eff := effectFromFields(effectFieldsOf(
			id, projID, opID, fileID, beforeVID, afterVID,
			rID, p, fromRootID, fromPath, op, entryKind, ordinal, createdTS,
			bID, origin, cause, actorLabel, sessionID, jobID, turn,
			toolCallID, toolName, batchID, captureQual, gitTransitionID, commandWindowID,
		))
		if epoch == "" {
			epoch = fallbackEpoch
		}
		eff.Epoch = epoch
		eff.ChangeClass = DeriveChangeClass(eff.Op, eff.EntryKind, changeClass)
		out = append(out, eff)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func ensureProjectEpochDB(ctx context.Context, q *db.Queries, projectID string) (string, error) {
	epoch, err := q.GetProjectSourceHistoryEpoch(ctx, projectID)
	if err != nil {
		return "", fmt.Errorf("read project source_history_epoch: %w", err)
	}
	if epoch != "" {
		return epoch, nil
	}
	epoch = uuid.NewString()
	if err := q.SetProjectSourceHistoryEpoch(ctx, db.SetProjectSourceHistoryEpochParams{
		SourceHistoryEpoch: epoch,
		ID:                 projectID,
	}); err != nil {
		return "", fmt.Errorf("init project source_history_epoch: %w", err)
	}
	return epoch, nil
}

// IsVersionVisibleOnBranch proves whether versionID belongs to (projectID, rootID, relPath)
// and is in the actual visible lineage of branch.
//   - Trunk readers see only trunk versions.
//   - Worker readers see versions on their own branch, or trunk versions that are
//     positively proved to be in the worker's shared pre-fork ancestry via either
//     branch-local lineage or the worker's frozen workspace baseline manifest.
//     When positive membership and lineage cannot be proved (missing baseline,
//     post-fork trunk edit, or pruned anchor), the version is withheld.
func (s *History) IsVersionVisibleOnBranch(
	ctx context.Context,
	projectID string,
	branch sourcebranch.ID,
	rootID, relPath, versionID string,
	baselinePath, branchRoot string,
	roots []projectroot.RootRef,
) (bool, error) {
	if s == nil || s.sqlDB == nil {
		return false, fmt.Errorf("ledger not configured")
	}
	tx, err := s.sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var vProject, vFile, vBranch, vRoot, vPath string
	err = tx.QueryRowContext(ctx, `
		SELECT project_id, file_id, branch_id, root_id, path
		FROM source_versions
		WHERE id = ?
	`, versionID).Scan(&vProject, &vFile, &vBranch, &vRoot, &vPath)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup version lineage: %w", err)
	}
	if vProject != projectID || vRoot != rootID || vPath != relPath {
		return false, nil
	}
	targetBranch := sourcebranch.ID(vBranch)
	if !branch.IsWorker() {
		return targetBranch == sourcebranch.Trunk, nil
	}
	if targetBranch == branch {
		return true, nil
	}
	if targetBranch != sourcebranch.Trunk {
		// Sibling worker branch: never visible.
		return false, nil
	}

	// Target is a trunk version viewed from a worker branch.
	// Path 1: The worker branch has recorded versions for this file; walk its
	// actual parent_version_id / derived_from_version_id lineage chain.
	var branchHeadID string
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM source_versions
		WHERE project_id = ? AND branch_id = ? AND file_id = ?
		ORDER BY seq DESC LIMIT 1
	`, projectID, branch.String(), vFile).Scan(&branchHeadID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("lookup branch file head: %w", err)
	}
	if err == nil && branchHeadID != "" {
		ok, walkErr := versionInLineageTx(ctx, tx, projectID, branchHeadID, versionID)
		if walkErr != nil {
			return false, walkErr
		}
		if ok {
			return true, nil
		}
	}

	// Path 2: Prove positive file membership and exact frozen ledger version
	// identity from either the sealed baseline manifest or (for checkpointed
	// branches without a hashed manifest) the branch's preserved creation/refresh
	// source snapshot. Never infer identity by matching content digests.
	var anchor workspacebaseline.SourceVersionAnchor
	switch {
	case strings.TrimSpace(baselinePath) != "":
		reader, openErr := workspacebaseline.Open(ctx, baselinePath, workspacebaseline.ContentStore(baselinePath))
		if openErr != nil {
			return false, openErr
		}
		defer func() { _ = reader.Close() }()

		entry, exists, lookupErr := reader.LookupIdentity(ctx, roots, rootID, relPath)
		if lookupErr != nil {
			return false, fmt.Errorf("look up baseline file: %w", lookupErr)
		}
		if !exists || entry.Deleted || entry.Opaque || entry.SHA256 == "" {
			return false, nil
		}
		a, anchored, anchorErr := reader.LookupSourceVersion(ctx, rootID, relPath)
		if anchorErr != nil {
			return false, fmt.Errorf("look up baseline version: %w", anchorErr)
		}
		if !anchored || !strings.EqualFold(a.SHA256, entry.SHA256) {
			return false, nil
		}
		anchor = a
	case strings.TrimSpace(branchRoot) != "":
		snap, ok, loadErr := workspacebaseline.LoadBranchSourceSnapshot(branchRoot)
		if loadErr != nil || !ok {
			return false, loadErr
		}
		a, ok := snap.Lookup(rootID, relPath)
		if !ok {
			return false, nil
		}
		anchor = a
	default:
		return false, nil
	}
	if anchor.FileID != vFile || anchor.VersionID == "" || anchor.SHA256 == "" {
		return false, nil
	}

	// Verify the exact anchored trunk version is still retained in source_versions;
	// if pruned or mismatched, withhold unverifiable shared history.
	var anchorState, anchorSHA string
	err = tx.QueryRowContext(ctx, `
		SELECT state, content_sha256
		FROM source_versions
		WHERE id = ?
		  AND project_id = ?
		  AND file_id = ?
		  AND branch_id = ?
		  AND root_id = ?
		  AND path = ?
	`, anchor.VersionID, projectID, vFile, sourcebranch.Trunk.String(), rootID, relPath).Scan(&anchorState, &anchorSHA)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("verify frozen baseline anchor: %w", err)
	}
	if anchorState != "content" || !strings.EqualFold(anchorSHA, anchor.SHA256) {
		return false, nil
	}
	return versionInLineageTx(ctx, tx, projectID, anchor.VersionID, versionID)
}

func versionInLineageTx(ctx context.Context, tx *sql.Tx, projectID, startID, targetID string) (bool, error) {
	queue := []string{startID}
	visited := map[string]bool{startID: true}
	for steps := 0; len(queue) > 0 && steps < 4096; steps++ {
		cur := queue[0]
		queue = queue[1:]
		if cur == targetID {
			return true, nil
		}
		var parentID, derivedID sql.NullString
		err := tx.QueryRowContext(ctx, `
			SELECT parent_version_id, derived_from_version_id
			FROM source_versions
			WHERE id = ? AND project_id = ?
		`, cur, projectID).Scan(&parentID, &derivedID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("walk version lineage: %w", err)
		}
		for _, next := range []sql.NullString{parentID, derivedID} {
			if next.Valid && next.String != "" && !visited[next.String] {
				visited[next.String] = true
				queue = append(queue, next.String)
			}
		}
	}
	return false, nil
}
