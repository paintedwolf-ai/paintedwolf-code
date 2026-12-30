package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	awaitstore "github.com/lycaon/lycaon/internal/await"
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
		if !conditionNeedsRootGrant(cond.Kind) {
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
	if allowed, err := checkWholeWatch(ctx, s, reg); err != nil {
		return err
	} else if !allowed {
		return invalidField("conditions", "watch source access has changed")
	}
	return nil
}

// restsOn is the registration as an observation of this kind needs it: without
// the folders that only its other conditions read.
func (r Registration) restsOn(kind string) Registration {
	r.Conditions = slices.DeleteFunc(slices.Clone(r.Conditions), func(c awaitstore.Condition) bool {
		return conditionNeedsRootGrant(c.Kind) && c.Kind != kind
	})
	return r
}

type authorityAnswer struct {
	allowed bool
	reason  AuthorityReason
	err     error
}

// withheld is why a match that has been promised to its reader is told without
// its evidence, or empty if nothing is withheld.
func (a authorityAnswer) withheld() (AuthorityReason, error) {
	if errors.Is(a.err, ErrSourceUnchecked) {
		return AuthorityReasonSourceUnchecked, nil
	}
	if a.err != nil || a.allowed {
		return "", a.err
	}
	return a.reason, nil
}

// matchAuthority answers which observations of one watch may be shown. Each
// asks only for what it rests on, and the same is asked once.
func matchAuthority(ctx context.Context, s *Store, reg Registration) func(kind string) authorityAnswer {
	answers := map[string]authorityAnswer{}
	return func(kind string) authorityAnswer {
		if !conditionNeedsRootGrant(kind) {
			kind = ""
		}
		answer, asked := answers[kind]
		if !asked {
			answer.allowed, answer.reason, answer.err = checkWatchAuthority(s, ctx, reg, kind)
			if !answer.allowed && answer.reason == "" {
				answer.reason = AuthorityReasonSourceUnavailable
			}
			answers[kind] = answer
		}
		return answer
	}
}

// checkedKinds names each kind of condition that is checked by itself. The empty
// one stands for all that read no folder.
func (r Registration) checkedKinds() []string {
	kinds := []string{""}
	for _, c := range r.Conditions {
		if conditionNeedsRootGrant(c.Kind) && !slices.Contains(kinds, c.Kind) {
			kinds = append(kinds, c.Kind)
		}
	}
	return kinds
}

// checkWholeWatch reports whether reg may be registered or kept, which takes a
// clear answer for every condition.
func checkWholeWatch(ctx context.Context, s *Store, reg Registration) (bool, error) {
	for _, kind := range reg.checkedKinds() {
		if allowed, _, err := checkWatchAuthority(s, ctx, reg, kind); err != nil || !allowed {
			return false, err
		}
	}
	return true, nil
}

// everyCondition reports whether all that a watch says may be shown, and names
// the kinds of condition that see nothing now because their folder cannot be checked.
func everyCondition(reg Registration, may func(kind string) authorityAnswer) (allowed bool, unchecked []string, err error) {
	allowed = true
	for _, kind := range reg.checkedKinds() {
		reason, err := may(kind).withheld()
		if err != nil {
			return false, nil, err
		}
		if reason == AuthorityReasonSourceUnchecked {
			unchecked = append(unchecked, kind)
		}
		allowed = allowed && reason == ""
	}
	return allowed, unchecked, nil
}

// authorizeSourceRead reports whether a condition of this kind may be read for reg.
func authorizeSourceRead(ctx context.Context, s *Store, reg Registration, kind string) (bool, error) {
	if reg.Owner.Kind == OwnerPerson {
		sw, err := s.Standing().Get(ctx, reg.Owner.ProjectID, reg.WatchID)
		if err != nil || sw.State != StateEnabled || sw.Revision != reg.Lifecycle.Revision {
			return false, err
		}
		return authorizeStandingUse(ctx, s.Standing(), sw)
	}
	if allowed, _, err := checkWatchAuthority(s, ctx, reg, kind); err != nil {
		return false, err
	} else if !allowed {
		return false, s.MarkSourceLost(ctx, reg.WatchID)
	}
	return true, nil
}

// A queued group may outlive its original subscriber. Attribute the probe only to a current grant.
func filterProbeSubscribers(ctx context.Context, s *Store, group *probeGroup) error {
	for key, sub := range group.subscribers {
		reg, err := loadRegistrationByIDTx(ctx, s.db, sub.watchID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !reg.Lifecycle.State.IsWatching() {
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
		allowed, err := authorizeSourceRead(ctx, s, reg, group.key.Kind)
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
	seen := make(map[[2]string]bool)
	for _, match := range batch.Matches {
		if asked := [2]string{match.WatchID, match.SourceKind}; seen[asked] {
			continue
		} else {
			seen[asked] = true
		}
		reg, err := loadRegistrationByIDTx(ctx, s.db, match.WatchID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if ok, err := authorizeSourceRead(ctx, s, reg, match.SourceKind); !ok || err != nil {
			return false, err
		}
	}
	return true, nil
}
