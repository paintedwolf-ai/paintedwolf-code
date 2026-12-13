package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/workspace"
)

// WorkerBranch intersects the current project grants with the worker's private layout.
// The stored layout describes source paths. Only the materialized branch may be probed.
func (auth Authority) WorkerBranch(root string) (Authority, error) {
	refs, err := workspace.BranchRootRefs(root)
	if err != nil {
		return Authority{}, err
	}
	parent := auth
	auth.Roots = nil
	auth.RootPaths = nil
	auth.ProjectDir = root
	for _, ref := range refs {
		grant, ok := boundWatchRoot(parent, ref.ID)
		if !ok || ref.Outside {
			continue
		}
		grant.SourcePath, grant.Path = grant.Path, ref.Path
		grant.PrivateBranch = true
		auth.Roots = append(auth.Roots, grant)
		auth.RootPaths = append(auth.RootPaths, grant.Path)
	}
	return auth, nil
}

func bindAgentSources(req *RegisterRequest) error {
	req.Conditions = slices.Clone(req.Conditions)
	for i, cond := range req.Conditions {
		if cond.Kind != "file_change" && cond.Kind != "git_ref" {
			continue
		}
		grant, ok := resolveWatchRootGrant(req.Authority, cond.Root)
		if !ok || confine.PathObservationRestricted(grant.Path) {
			return invalidField(fmt.Sprintf("conditions.%d.root", i), "unknown or ambiguous project folder")
		}
		req.Conditions[i].Root = grant.RootID
	}
	return nil
}

func verifyAgentCapture(s *Store, ctx context.Context, req RegisterRequest) error {
	reg := Registration{Owner: req.Owner, Conditions: req.Conditions, Authority: req.Authority}
	if allowed, _, err := checkWatchAuthority(s, ctx, reg); err != nil {
		return err
	} else if !allowed {
		return invalidField("conditions", "watch source access has changed")
	}
	return nil
}

func authorizeSourceRead(ctx context.Context, s *Store, reg Registration) (bool, error) {
	if reg.Owner.Kind == OwnerPerson {
		sw, err := s.Standing().Get(ctx, reg.Owner.ProjectID, reg.WatchID)
		if err != nil || sw.State != StateEnabled || sw.Revision != reg.Lifecycle.Revision {
			return false, err
		}
		return authorizeStandingUse(ctx, s.Standing(), sw)
	}
	if allowed, _, err := checkWatchAuthority(s, ctx, reg); err != nil {
		return false, err
	} else if !allowed {
		return false, s.MarkSourceLost(ctx, reg.WatchID)
	}
	return true, nil
}

// A queued group may outlive its original subscriber. Attribute the probe only to a current grant.
func filterProbeSubscribers(ctx context.Context, s *Store, group *probeGroup) error {
	for key, sub := range group.subscribers {
		reg, err := scanRegistration(s.db.QueryRowContext(ctx, `SELECT `+registrationColumns+` FROM watch_registrations WHERE watch_id=?`, sub.watchID))
		if errors.Is(err, sql.ErrNoRows) || err == nil && reg.Lifecycle.State != StateLive && reg.Lifecycle.State != StateEnabled {
			delete(group.subscribers, key)
			if errors.Is(err, sql.ErrNoRows) || reg.Owner.Kind != OwnerPerson {
				retireWatchRuntime(s, sub.watchID)
			}
			continue
		}
		if err != nil {
			return err
		}
		if sub.altIdx >= len(reg.Conditions) {
			delete(group.subscribers, key)
			continue
		}
		current, ok := buildProbeKey(reg.Owner, reg.Authority, reg.Conditions[sub.altIdx])
		if !ok || current != group.key {
			delete(group.subscribers, key)
			continue
		}
		allowed, err := authorizeSourceRead(ctx, s, reg)
		if err != nil {
			return err
		}
		if !allowed {
			delete(group.subscribers, key)
			continue
		}
		group.owner, group.authority, group.toolCallID = reg.Owner, reg.Authority, reg.InvocationID
	}
	return nil
}

func authorizeWakeBatch(ctx context.Context, s *Store, batch CollectedBatch) (bool, error) {
	seen := make(map[string]bool)
	for _, match := range batch.Matches {
		if seen[match.WatchID] {
			continue
		}
		seen[match.WatchID] = true
		reg, err := scanRegistration(s.db.QueryRowContext(ctx, `SELECT `+registrationColumns+` FROM watch_registrations WHERE watch_id=?`, match.WatchID))
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if ok, err := authorizeSourceRead(ctx, s, reg); !ok || err != nil {
			return false, err
		}
	}
	return true, nil
}
