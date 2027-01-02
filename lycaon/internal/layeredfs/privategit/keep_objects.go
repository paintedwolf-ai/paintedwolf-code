package privategit

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
)

// keptObjects is what a repository's lease retains, as far as this process knows.
type keptObjects struct {
	tips map[string]struct{}
	// commits are some of the tips. What they reach need not be listed again.
	commits []string
}

// beyond leaves out the refs that still are as the project gave them: those the project keeps itself.
func (n namedObjects) beyond(initial map[string]string) namedObjects {
	n.refs = refsBeyond(n.refs, initial)
	return n
}

// refsBeyond gives the refs that differ from initial, or all when the start is unknown.
func refsBeyond(refs, initial map[string]string) map[string]string {
	own := maps.Clone(refs)
	maps.DeleteFunc(own, func(ref, oid string) bool { return initial[ref] == oid })
	return own
}

// sameBeyond reports whether refs are what restoring saved gives: the saved refs, and otherwise those the
// project gave.
func sameBeyond(refs, saved, initial map[string]string) bool {
	for ref, oid := range saved {
		if refs[ref] != oid {
			return false
		}
	}
	for ref, oid := range refs {
		if _, found := saved[ref]; !found && initial[ref] != oid {
			return false
		}
	}
	return true
}

func (n namedObjects) commits() []string {
	commits := slices.Concat(slices.Collect(maps.Values(n.refs)), n.stashes)
	if n.head.oid != "" {
		commits = append(commits, n.head.oid)
	}
	return commits
}

// keepNamed adds to the repository's lease what named has beyond the project, and gives all that the lease
// retains. Only what no earlier call kept is read. A checkpoint gets a lease of its own on the same.
func (m *Manager) keepNamed(ctx context.Context, view *managedView, repoRel string, opened *openedRepo, named namedObjects, checkpointID string) (leaseID string, objects []string, err error) {
	select {
	case view.keeping <- struct{}{}:
		defer func() { <-view.keeping }()
	case <-ctx.Done():
		return "", nil, ctx.Err()
	}
	view.mu.Lock()
	repo := view.repos[repoRel]
	var known initializedRepo
	if repo != nil {
		known = *repo
	}
	view.mu.Unlock()

	own := named.beyond(known.initialRefs)
	tips, err := own.tips(ctx, m.store.ObjectsDir())
	if err != nil {
		return "", nil, err
	}
	if known.leaseID == "" {
		known.kept = keptObjects{}
	}
	added := slices.DeleteFunc(tips, func(oid string) bool {
		_, kept := known.kept.tips[oid]
		return kept
	})
	var metrics InitMetrics
	if len(added) > 0 {
		request := retainRequest{tips: added, beyond: known.kept.commits, project: known.projectObjects}
		if metrics, objects, err = opened.retain(ctx, m.store, request); err != nil {
			return "", nil, err
		}
	}
	if known.leaseID != "" {
		if objects, err = m.store.extendLease(known.leaseID, objects); err != nil {
			return "", nil, because(CauseStoreFailed, err)
		}
		kept := keptObjects{tips: maps.Clone(known.kept.tips), commits: own.commits()}
		if kept.tips == nil {
			kept.tips = make(map[string]struct{}, len(added))
		}
		for _, oid := range added {
			kept.tips[oid] = struct{}{}
		}
		view.mu.Lock()
		if now := view.repos[repoRel]; now != nil && now.leaseID == known.leaseID {
			now.kept = kept
			now.metrics.add(metrics)
		}
		view.mu.Unlock()
	}
	if checkpointID == "" || len(objects) == 0 {
		return "", objects, nil
	}
	leaseID, err = m.store.RetainForCheckpoint(checkpointID, objects)
	return leaseID, objects, because(CauseStoreFailed, err)
}

func (m *InitMetrics) add(more InitMetrics) {
	m.ObjectsImported += more.ObjectsImported
	m.ObjectsReused += more.ObjectsReused
	m.BytesImported += more.BytesImported
	m.BytesReused += more.BytesReused
}

// extendLease adds objects to a lease, and gives what it retains as RetainForCheckpoint takes it.
func (s *RetainedObjectStore) extendLease(leaseID string, objects []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lease := s.leases[leaseID]
	if lease == nil {
		return nil, fmt.Errorf("%w: %q", ErrLeaseNotFound, leaseID)
	}
	if len(objects) > 0 {
		oids, packs := resolveLeaseTargetsLocked(s, objects)
		grown := &leaseRecord{id: lease.id, kind: lease.kind, holder: lease.holder, oids: union(lease.oids, oids), packs: union(lease.packs, packs)}
		if len(grown.oids) != len(lease.oids) || len(grown.packs) != len(lease.packs) {
			if err := persistStoreLeaseRecordLocked(s, grown); err != nil {
				return nil, err
			}
			s.leases[leaseID], lease = grown, grown
		}
	}
	held := slices.Sorted(maps.Keys(lease.oids))
	for _, pack := range slices.Sorted(maps.Keys(lease.packs)) {
		held = append(held, "pack:"+pack)
	}
	return held, nil
}

func union(a, b map[string]struct{}) map[string]struct{} {
	all := make(map[string]struct{}, len(a)+len(b))
	maps.Copy(all, a)
	maps.Copy(all, b)
	return all
}

// leaseIsEmpty reports a lease that retains nothing yet.
func (s *RetainedObjectStore) leaseIsEmpty(leaseID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	lease := s.leases[leaseID]
	return lease != nil && len(lease.oids) == 0 && len(lease.packs) == 0
}

// keepStarts copies what a mounted view's new repositories start from into the store, while the worker
// already uses them. A command or checkpoint that adds objects waits for this, and reports a failure.
// view.mu is held.
func (view *managedView) keepStarts(mgr *Manager, repos map[string]*initializedRepo) {
	if view.released {
		return
	}
	for repoRel, repo := range repos {
		if view.materialized || repo == nil || !repo.verified || !mgr.store.leaseIsEmpty(repo.leaseID) {
			continue
		}
		view.keepers.Go(func() {
			if err := keepRepo(view.keepCtx, mgr, view, repoRel, nil); err != nil && view.keepCtx.Err() == nil {
				slog.WarnContext(view.keepCtx, "privategit: what a worker starts from is not kept yet", "view_id", view.viewID, "repository", repoRel, "err", err)
			}
		})
	}
}

// retainNewPrivateObjects keeps what an operation added to the repository. What it only started from is
// kept beside the work, which no operation waits for.
func retainNewPrivateObjects(ctx context.Context, mgr *Manager, view *managedView, repoRel string) error {
	if mgr == nil || view == nil {
		return nil
	}
	repoRel = cleanSlashRel(repoRel)
	if mgr.cfg.FailObjectRetentionHook != nil {
		if err := mgr.cfg.FailObjectRetentionHook(view.viewID, repoRel); err != nil {
			return fmt.Errorf("%w: %w", ErrCorruptObjectStore, err)
		}
	}
	return keepRepo(ctx, mgr, view, repoRel, func(tips []string, repo initializedRepo) bool {
		return repo.startTips != nil && !slices.ContainsFunc(tips, func(oid string) bool {
			_, started := repo.startTips[oid]
			_, kept := repo.kept.tips[oid]
			return !started && !kept
		})
	})
}

// keepRepo keeps what the repository names now, unless settled says that nothing of it is new.
func keepRepo(ctx context.Context, mgr *Manager, view *managedView, repoRel string, settled func(tips []string, repo initializedRepo) bool) error {
	view.mu.Lock()
	var repo initializedRepo
	if known := view.repos[repoRel]; known != nil {
		repo = *known
	}
	view.mu.Unlock()
	if repo.privateGitDir == "" {
		return nil
	}
	opened, err := openViewRepo(mgr, view, repo.privateGitDir)
	if err != nil {
		return because(CauseRepositoryUnreadable, err)
	}
	defer opened.close()
	named, err := opened.namedObjects()
	if err != nil {
		return err
	}
	if settled != nil {
		tips, err := named.beyond(repo.initialRefs).tips(ctx, mgr.store.ObjectsDir())
		if err != nil {
			return err
		}
		if settled(tips, repo) {
			return nil
		}
	}
	_, _, err = mgr.keepNamed(ctx, view, repoRel, opened, named, "")
	return err
}

func tipSet(tips []string) map[string]struct{} {
	set := make(map[string]struct{}, len(tips))
	for _, oid := range tips {
		set[strings.ToLower(oid)] = struct{}{}
	}
	return set
}
