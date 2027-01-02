package project

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// RootPaths returns the path of every root of every registered project.
func (r *SQLRegistry) RootPaths(ctx context.Context) ([]string, error) {
	return storedRootPaths(ctx, r.queries)
}

// HoldRoots calls fn with the path of every stored root, and no root is added,
// moved or detached until fn returns. A project that had found its folder before
// then is among them; a later one looks for its folder after fn.
func (r *SQLRegistry) HoldRoots(ctx context.Context, fn func(paths []string) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	paths, err := storedRootPaths(ctx, r.queries.WithTx(tx))
	if err != nil {
		return err
	}
	return fn(paths)
}

func storedRootPaths(ctx context.Context, q *db.Queries) ([]string, error) {
	rows, err := q.ListAllProjectRoots(ctx)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(rows))
	for _, row := range rows {
		paths = append(paths, row.Path)
	}
	return paths, nil
}

func (r *SQLRegistry) AttachRoot(ctx context.Context, id string, params AttachRootParams) (*RootChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	unlock, err := LockAttachmentPaths(ctx, params.Path)
	if err != nil {
		return nil, err
	}
	defer unlock()
	change, err := r.attachRootLocked(ctx, id, params)
	if err != nil {
		return nil, err
	}
	r.notifyProjectEvents()
	return change, nil
}

func (r *SQLRegistry) attachRootLocked(ctx context.Context, id string, params AttachRootParams) (*RootChange, error) {
	lock := r.folders.acquire(id)
	defer lock.Unlock()
	leftover, err := r.leftoverDraftForProject(ctx, id)
	if err != nil {
		return nil, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	before, err := r.loadProject(ctx, q, id)
	if err != nil {
		return nil, err
	}
	r.nameChats(before)
	if before.IsDraft {
		return nil, ErrDraftRootImmutable
	}
	blockers, err := q.CountProjectBlockingDependents(ctx, id)
	if err != nil {
		return nil, err
	}
	if blockers > 0 {
		return nil, ErrProjectBusy
	}
	added, err := attachRootTx(ctx, q, id, before.Roots, r.assignmentReserved(id), r.databases.labels(id), params, RootKindAttached)
	if err != nil {
		return nil, err
	}
	if err := q.BumpProjectRootsGeneration(ctx, id); err != nil {
		return nil, err
	}
	after, err := r.loadProject(ctx, q, id)
	if err != nil {
		return nil, err
	}
	after.LeftoverDraft = leftover
	publish, err := r.databases.record(ctx, q, before, after)
	if err != nil {
		return nil, err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, after); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	publish()
	lock.changes.Add(1)
	return &RootChange{
		Before: before, After: after, Added: &added, Changed: true, RootContextChanged: true,
	}, nil
}

func (r *SQLRegistry) DetachRoot(ctx context.Context, id, rootID string) (*RootChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	change, err := r.detachRootLocked(ctx, id, rootID)
	if err != nil {
		return nil, err
	}
	r.notifyProjectEvents()
	return change, nil
}

// detachRootLocked also takes a folder from a project that cannot be opened: the
// folder can be the reason, and the project then opens again with its chats.
func (r *SQLRegistry) detachRootLocked(ctx context.Context, id, rootID string) (*RootChange, error) {
	lock := r.folders.acquire(id)
	defer lock.Unlock()
	leftover, err := r.leftoverDraftForProject(ctx, id)
	if err != nil {
		return nil, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	before, err := r.loadProjectForRemoval(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if before.Outside.ID == "" {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id) // Its deletion has begun.
	}
	r.nameChats(before)
	if before.IsDraft {
		return nil, ErrDraftRootImmutable
	}
	rootRow, err := q.GetProjectRootByID(ctx, db.GetProjectRootByIDParams{
		ID:        rootID,
		ProjectID: id,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s", ErrRootNotFound, rootID)
		}
		return nil, err
	}
	removed, ok := rootByID(before.Roots, rootID)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrRootNotFound, rootID)
	}
	allRoots, err := q.ListProjectRoots(ctx, id)
	if err != nil {
		return nil, err
	}
	var blockers int64
	if len(allRoots) > 1 {
		blockers, err = q.CountProjectBlockingDependents(ctx, id)
	} else {
		blockers, err = q.CountRootBlockingDependents(ctx, db.CountRootBlockingDependentsParams{
			ProjectID: id,
			RootID:    db.NullString(rootID),
		})
	}
	if err != nil {
		return nil, err
	}
	// A forced removal discards unsaved edits, never work that still runs.
	if !forcedLifecycle(ctx) {
		var unsavedDocuments int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM editor_documents WHERE project_id = ? AND root_id = ? AND `+db.UnsavedEditorText, id, rootID).Scan(&unsavedDocuments); err != nil {
			return nil, err
		}
		blockers += unsavedDocuments
	}
	if blockers > 0 {
		return nil, ErrRootBusy
	}
	wasPrimary := rootRow.IsPrimary != 0
	remaining := make([]db.ProjectRoots, 0, len(allRoots)-1)
	for _, row := range allRoots {
		if row.ID != rootID {
			remaining = append(remaining, row)
		}
	}
	var replacement db.ProjectRoots
	for _, row := range remaining {
		if row.IsPrimary != 0 {
			replacement = row
			break
		}
	}
	if replacement.ID == "" && len(remaining) > 0 {
		replacement = remaining[0]
		for _, row := range remaining[1:] {
			if row.AddedAt < replacement.AddedAt {
				replacement = row
			}
		}
	}
	if wasPrimary && replacement.ID != "" {
		if err := q.ClearProjectPrimary(ctx, id); err != nil {
			return nil, err
		}
		if err := q.SetProjectRootPrimary(ctx, db.SetProjectRootPrimaryParams{
			ID:        replacement.ID,
			ProjectID: id,
		}); err != nil {
			return nil, err
		}
	}
	var replacementID sql.NullString
	if replacement.ID != "" {
		replacementID = db.NullString(replacement.ID)
	}
	if err := q.ReassignSessionsWorkspaceRoot(ctx, db.ReassignSessionsWorkspaceRootParams{
		WorkspaceRootID:   replacementID,
		UpdatedAt:         timelayout.Format(time.Now().UTC()),
		ProjectID:         id,
		WorkspaceRootID_2: db.NullString(rootID),
	}); err != nil {
		return nil, err
	}
	if err := q.DeleteProjectRoot(ctx, db.DeleteProjectRootParams{
		ID:        rootID,
		ProjectID: id,
	}); err != nil {
		return nil, err
	}
	if err := q.BumpProjectRootsGeneration(ctx, id); err != nil {
		return nil, err
	}
	after, err := r.loadProjectForRemoval(ctx, q, id)
	if err != nil {
		return nil, err
	}
	after.LeftoverDraft = leftover
	publish, err := r.databases.record(ctx, q, before, after)
	if err != nil {
		return nil, err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, after); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	publish()
	lock.changes.Add(1)
	r.retired.record(id, removed.Variable)
	return &RootChange{
		Before: before, After: after, Removed: &removed, Changed: true, RootContextChanged: true,
	}, nil
}

func (r *SQLRegistry) PatchRoot(ctx context.Context, id, rootID string, params PatchRootParams) (*RootChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if params.IsPrimary == nil && params.Label == nil {
		p, err := r.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if _, ok := rootByID(p.Roots, rootID); !ok {
			return nil, fmt.Errorf("%w: %s", ErrRootNotFound, rootID)
		}
		return &RootChange{Before: p, After: cloneProject(p)}, nil
	}
	change, err := r.patchRootLocked(ctx, id, rootID, params)
	if err != nil {
		return nil, err
	}
	if change.Changed {
		r.notifyProjectEvents()
	}
	return change, nil
}

func (r *SQLRegistry) patchRootLocked(ctx context.Context, id, rootID string, params PatchRootParams) (*RootChange, error) {
	lock := r.folders.acquire(id)
	defer lock.Unlock()
	leftover, err := r.leftoverDraftForProject(ctx, id)
	if err != nil {
		return nil, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	before, err := r.loadProject(ctx, q, id)
	if err != nil {
		return nil, err
	}
	r.nameChats(before)
	if before.IsDraft {
		return nil, ErrDraftRootImmutable
	}
	blockers, err := q.CountProjectBlockingDependents(ctx, id)
	if err != nil {
		return nil, err
	}
	if blockers > 0 {
		return nil, ErrProjectBusy
	}
	if _, err := q.GetProjectRootByID(ctx, db.GetProjectRootByIDParams{
		ID:        rootID,
		ProjectID: id,
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s", ErrRootNotFound, rootID)
		}
		return nil, err
	}
	rootContextChanged := false
	changed := false
	retiredVar := ""
	current, _ := rootByID(before.Roots, rootID)
	if params.Label != nil {
		normalized, err := NormalizeRootDisplayLabel(*params.Label)
		if err != nil {
			return nil, err
		}
		rows, err := q.ListProjectRoots(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.ID != rootID && strings.EqualFold(row.Label, normalized) {
				return nil, fmt.Errorf("%w: %s", ErrDuplicateRootLabel, normalized)
			}
		}
		if current.Label != normalized {
			if rootLabelInUse(r.databases.labels(id), normalized) {
				return nil, ErrReservedRootLabel
			}
			occupied := make(map[string]struct{}, len(rows))
			for _, row := range rows {
				if row.ID != rootID && row.Variable != "" {
					occupied[row.Variable] = struct{}{}
				}
			}
			retired := r.assignmentReserved(id)
			if current.Variable != "" {
				if retired == nil {
					retired = map[string]struct{}{}
				}
				retired[current.Variable] = struct{}{}
			}
			newVariable := AllocateRootVariable(normalized, occupied, retired)
			if err := q.UpdateProjectRootLabel(ctx, db.UpdateProjectRootLabelParams{
				Label:     normalized,
				Variable:  newVariable,
				ID:        rootID,
				ProjectID: id,
			}); err != nil {
				if db.IsUniqueConstraint(err) {
					return nil, fmt.Errorf("%w: %s", ErrDuplicateRootLabel, normalized)
				}
				return nil, err
			}
			if current.Variable != "" && current.Variable != newVariable {
				retiredVar = current.Variable
			}
			// A rename retires the old @label spelling and variable name, so it is a new generation.
			changed = true
			rootContextChanged = true
		}
	}
	if params.IsPrimary != nil && *params.IsPrimary && !current.IsPrimary {
		if err := q.ClearProjectPrimary(ctx, id); err != nil {
			return nil, err
		}
		if err := q.SetProjectRootPrimary(ctx, db.SetProjectRootPrimaryParams{
			ID:        rootID,
			ProjectID: id,
		}); err != nil {
			return nil, err
		}
		changed = true
		rootContextChanged = true
	}
	if !changed {
		after := cloneProject(before)
		after.LeftoverDraft = leftover
		return &RootChange{Before: before, After: after}, nil
	}
	if rootContextChanged {
		if err := q.BumpProjectRootsGeneration(ctx, id); err != nil {
			return nil, err
		}
	}
	after, err := r.loadProject(ctx, q, id)
	if err != nil {
		return nil, err
	}
	after.LeftoverDraft = leftover
	publish, err := r.databases.record(ctx, q, before, after)
	if err != nil {
		return nil, err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, after); err != nil {
		return nil, err
	}
	advance := func() {}
	if current.Label != afterLabel(after, rootID) {
		if advance, err = r.databases.advanceEpoch(ctx, tx, rootID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	publish()
	advance()
	lock.changes.Add(1)
	if retiredVar != "" {
		r.retired.record(id, retiredVar)
	}
	return &RootChange{
		Before: before, After: after, Changed: true, RootContextChanged: rootContextChanged,
	}, nil
}

func attachRootTx(ctx context.Context, q *db.Queries, projectID string, roots []Root, retired map[string]struct{}, reserved []string, params AttachRootParams, kind RootKind) (Root, error) {
	abs, err := ResolveExistingDir(params.Path)
	if err != nil {
		return Root{}, err
	}
	if _, err := q.GetProjectRootByPath(ctx, db.GetProjectRootByPathParams{
		ProjectID: projectID,
		Path:      abs,
	}); err == nil {
		return Root{}, fmt.Errorf("%w: %s", ErrDuplicateRoot, abs)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Root{}, err
	}
	wantPrimary := len(roots) == 0 || params.IsPrimary != nil && *params.IsPrimary
	if wantPrimary && len(roots) > 0 {
		if err := q.ClearProjectPrimary(ctx, projectID); err != nil {
			return Root{}, err
		}
	}
	now := time.Now().UTC()
	rootLabel := strings.TrimSpace(params.Label)
	if rootLabel == "" {
		existing := append([]string(nil), reserved...)
		for _, r := range roots {
			existing = append(existing, r.Label)
		}
		rootLabel = deriveUniqueRootLabel(existing, abs)
	} else {
		normalized, err := NormalizeRootDisplayLabel(rootLabel)
		if err != nil {
			return Root{}, err
		}
		if rootLabelInUse(reserved, normalized) {
			return Root{}, ErrReservedRootLabel
		}
		if rootLabelTaken(roots, normalized, "") {
			return Root{}, fmt.Errorf("%w: %s", ErrDuplicateRootLabel, normalized)
		}
		rootLabel = normalized
	}
	occupied := make(map[string]struct{}, len(roots))
	for _, r := range roots {
		if r.Variable != "" {
			occupied[r.Variable] = struct{}{}
		}
	}
	variable := AllocateRootVariable(rootLabel, occupied, retired)
	root := Root{
		ID:            uuid.NewString(),
		ProjectID:     projectID,
		Path:          abs,
		Label:         rootLabel,
		Variable:      variable,
		IsPrimary:     wantPrimary,
		GitRemoteHash: gitRemoteHash(ctx, abs),
		AddedAt:       now,
		Kind:          kind,
	}
	if err := q.CreateProjectRoot(ctx, db.CreateProjectRootParams{
		ID:            root.ID,
		ProjectID:     root.ProjectID,
		Path:          root.Path,
		Label:         root.Label,
		IsPrimary:     boolToInt64(root.IsPrimary),
		GitRemoteHash: db.NullString(root.GitRemoteHash),
		AddedAt:       timelayout.Format(root.AddedAt),
		Kind:          string(root.Kind),
		Variable:      root.Variable,
	}); err != nil {
		if db.IsUniqueConstraint(err) {
			return Root{}, fmt.Errorf("%w: %s", ErrDuplicateRoot, abs)
		}
		return Root{}, err
	}
	if kind == RootKindAttached {
		if rel, ok := projectroot.OutsideRel(fspath.CanonicalPath(abs)); ok {
			if err := db.AdoptOutsideTree(ctx, q, projectID, root.ID, rel); err != nil {
				return Root{}, fmt.Errorf("adopt outside files: %w", err)
			}
		}
	}
	return root, nil
}

func projectRootsByProjectID(all []db.ProjectRoots) map[string][]db.ProjectRoots {
	out := make(map[string][]db.ProjectRoots)
	for _, row := range all {
		out[row.ProjectID] = append(out[row.ProjectID], row)
	}
	return out
}

// rootsFromRows returns every root, also one whose date it cannot read, beside the
// error: a root left out would count as detached.
func rootsFromRows(rows []db.ProjectRoots) ([]Root, error) {
	out := make([]Root, 0, len(rows))
	var faults []error
	for _, row := range rows {
		addedAt, err := db.ParseTime(row.AddedAt)
		if err != nil {
			faults = append(faults, fmt.Errorf("added_at of %s: %w", row.Path, err))
		}
		out = append(out, Root{
			ID:            row.ID,
			ProjectID:     row.ProjectID,
			Path:          row.Path,
			Label:         row.Label,
			Variable:      row.Variable,
			IsPrimary:     row.IsPrimary != 0,
			GitRemoteHash: db.StringFromNull(row.GitRemoteHash),
			AddedAt:       addedAt,
			Kind:          RootKind(row.Kind),
		})
	}
	return out, errors.Join(faults...)
}
