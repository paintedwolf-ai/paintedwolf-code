package sessions

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// newCredentialRoot admits one root generation. refusal is why its anchor
// could not be opened, if it could not.
func newCredentialRoot(row db.ProjectRoots, anchor *pinnedRootAnchor, refusal error) *credentialRoot {
	r := &credentialRoot{
		projectID: row.ProjectID,
		id:        row.ID,
		path:      row.Path,
		label:     row.Label,
		anchor:    anchor,
		known:     map[string]bool{},
		settled:   make(chan struct{}),
		trace:     credentialRootTrace{lifetimeID: nextCredentialRootLifetime.Add(1)},
	}
	switch {
	case anchor != nil && hasValidRootFSIdentity(anchor.identity()):
	case errors.Is(refusal, descriptors.ErrCapacity):
		r.err = fmt.Errorf("%w: %w", projectroot.ErrCoverageUnavailable, refusal)
		r.failure.kind = credentialFailureCapacity
	default:
		r.err = errCredentialRootIdentityChanged
		r.failure.kind = credentialFailureTransient
		r.failure.transientExhausted = true
	}
	return r
}

func (r *credentialRoot) fsIdentity() fs.FileInfo {
	if r == nil {
		return nil
	}
	return r.anchor.identity()
}

func credentialRootKey(projectID, rootID string) string { return projectID + "\x00" + rootID }

func (r *credentialRoot) key() string { return credentialRootKey(r.projectID, r.id) }

func hasValidRootFSIdentity(info fs.FileInfo) bool {
	return info != nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func sameRootFSIdentity(recorded, current fs.FileInfo) bool {
	if recorded == nil || current == nil {
		return false
	}
	return os.SameFile(recorded, current)
}

// projectCurrent reports whether exactly the project's attached roots are
// admitted, still name the folders they were read from, and have nothing left
// to read. Evidence.Confirm decides whether what was read is current.
func (i *credentialIndex) projectCurrent(ctx context.Context, projectID string) (bool, error) {
	rows, err := i.files.queries.ListProjectRoots(ctx, projectID)
	if err != nil {
		return false, err
	}
	admitted := make(map[string]db.ProjectRoots, len(rows))
	for _, row := range rows {
		if !confine.PathObservationRestricted(row.Path) {
			admitted[credentialRootKey(row.ProjectID, row.ID)] = row
		}
	}
	infos := make(map[string]fs.FileInfo, len(admitted))
	for key, row := range admitted {
		if info, statErr := os.Lstat(row.Path); statErr == nil && hasValidRootFSIdentity(info) {
			infos[key] = info
		}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if _, forgotten := i.forgotten[projectID]; forgotten {
		return true, nil
	}
	for key, row := range admitted {
		root := i.roots[key]
		if root == nil || root.path != row.Path || !sameRootFSIdentity(root.fsIdentity(), infos[key]) || !root.settledLocked() {
			return false, nil
		}
	}
	for key, root := range i.roots {
		if _, attached := admitted[key]; root.projectID == projectID && !attached {
			return false, nil
		}
	}
	return true, nil
}

// admit reconciles the project's attached roots and schedules each one with
// something left to read.
func (i *credentialIndex) admit(ctx context.Context, projectID string) ([]*credentialRoot, error) {
	rows, err := i.files.queries.ListProjectRoots(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var admitted []db.ProjectRoots
	for _, row := range rows {
		if !confine.PathObservationRestricted(row.Path) {
			admitted = append(admitted, row)
		}
	}
	i.revalidateBlocked(admitted)
	return i.reconcileRoots(ctx, projectID, admitted), nil
}

func (i *credentialIndex) prepareReconcileCandidates(
	admitted []db.ProjectRoots,
	infos map[string]fs.FileInfo,
) (observed map[string]*credentialRoot, candidates map[string]*pinnedRootAnchor, refusals map[string]error, closed bool) {
	observed = make(map[string]*credentialRoot, len(admitted))
	var needAnchor []db.ProjectRoots
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		return nil, nil, nil, true
	}
	for _, row := range admitted {
		key := credentialRootKey(row.ProjectID, row.ID)
		root := i.roots[key]
		observed[key] = root
		if root == nil || root.path != row.Path || root.anchor == nil ||
			(infos[key] != nil && !os.SameFile(root.fsIdentity(), infos[key])) {
			needAnchor = append(needAnchor, row)
		}
	}
	i.mu.Unlock()
	candidates = make(map[string]*pinnedRootAnchor, len(needAnchor))
	refusals = make(map[string]error)
	for _, row := range needAnchor {
		key := credentialRootKey(row.ProjectID, row.ID)
		if anchor, err := i.walkFS.openAnchor(i.capacity, row.Path); anchor != nil {
			candidates[key] = anchor
		} else {
			refusals[key] = err
		}
	}
	return observed, candidates, refusals, false
}

func (i *credentialIndex) reconcileRoots(ctx context.Context, projectID string, admitted []db.ProjectRoots) []*credentialRoot {
	infos := make(map[string]fs.FileInfo, len(admitted))
	for _, row := range admitted {
		key := credentialRootKey(row.ProjectID, row.ID)
		if info, err := os.Lstat(row.Path); err == nil && hasValidRootFSIdentity(info) {
			infos[key] = info
		}
	}
	observed, candidates, refusals, closed := i.prepareReconcileCandidates(admitted, infos)
	if closed {
		return nil
	}
	var releaseAnchors []*pinnedRootAnchor
	var opened []string
	i.mu.Lock()
	if _, forgotten := i.forgotten[projectID]; i.closed || forgotten {
		i.mu.Unlock()
		for _, anchor := range candidates {
			releaseAnchors = append(releaseAnchors, anchor)
		}
		releaseOwnerAnchors(releaseAnchors)
		return nil
	}
	attached := make(map[string]bool, len(admitted))
	roots := make([]*credentialRoot, 0, len(admitted))
	for _, row := range admitted {
		key := credentialRootKey(row.ProjectID, row.ID)
		attached[key] = true
		root := i.roots[key]
		// If a concurrent admission already installed a newer generation while
		// we were unlocked, preserve the newer generation and discard our
		// stale candidate rather than clobbering it with outdated infos.
		if root != observed[key] && root != nil && root.path == row.Path && !root.withdrawn {
			root.label = row.Label
			roots = append(roots, root)
			continue
		}
		needsReplace := root == nil || root.path != row.Path
		if !needsReplace {
			currentInfo := infos[key]
			recorded := root.fsIdentity()
			switch {
			case recorded != nil && currentInfo != nil && !os.SameFile(recorded, currentInfo):
				needsReplace = true
			case recorded == nil && currentInfo != nil:
				needsReplace = true
			case recorded != nil && currentInfo == nil:
				// A vanished folder retires its anchor; the folder's return re-anchors.
				needsReplace = true
			}
		}
		if needsReplace {
			candidate := candidates[key]
			delete(candidates, key)
			replacement := newCredentialRoot(row, candidate, refusals[key])
			if replacement.failure.kind == credentialFailureCapacity {
				i.retryWhenCapacityFreesLocked(ctx, projectID)
			}
			if root != nil {
				if a := i.detach(root); a != nil {
					releaseAnchors = append(releaseAnchors, a)
				}
				// Both generations use the same access lock for this key.
				replacement.known = root.known
			}
			root = replacement
			i.roots[key] = root
			if root.err == nil {
				opened = append(opened, root.path)
			}
		}
		root.label = row.Label
		roots = append(roots, root)
	}
	for _, anchor := range candidates {
		releaseAnchors = append(releaseAnchors, anchor)
	}
	for key, root := range i.roots {
		if root.projectID == projectID && !attached[key] {
			if a := i.withdraw(ctx, root); a != nil {
				releaseAnchors = append(releaseAnchors, a)
			}
		}
	}
	for _, root := range roots {
		i.kickLocked(ctx, root)
	}
	i.mu.Unlock()
	releaseOwnerAnchors(releaseAnchors)
	for _, path := range opened {
		i.watch(ctx, path)
	}
	return roots
}

// withdraw stops a root's work and retires its bindings in the background. It
// requires i.mu and returns any retired root anchor to release outside i.mu.
func (i *credentialIndex) withdraw(ctx context.Context, root *credentialRoot) *pinnedRootAnchor {
	anchor := i.detach(root)
	ctx, finish, err := i.work.Begin(context.WithoutCancel(ctx))
	if err != nil {
		return anchor
	}
	go func() {
		defer finish()
		if err := i.retire(ctx, root); err != nil && !errors.Is(err, context.Canceled) {
			slog.WarnContext(ctx, "credential-file evidence retirement failed", "project_id", root.projectID, "root_id", root.id)
		}
	}()
	return anchor
}

// detach removes a root from the index and cancels its runner. It requires
// i.mu and returns the root's pinned anchor so callers release it outside i.mu.
func (i *credentialIndex) detach(root *credentialRoot) *pinnedRootAnchor {
	root.withdrawn = true
	if root.cancel != nil {
		root.cancel()
	}
	if i.roots[root.key()] == root {
		delete(i.roots, root.key())
	}
	i.signal(root)
	return root.anchor
}
