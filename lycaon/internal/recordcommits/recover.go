package recordcommits

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
)

// RecoverAll settles what every ended run left. It returns the errors it met
// and never stops a session from opening.
func (s *Store) RecoverAll(ctx context.Context) error {
	sessions, err := s.queries.ListSessionsWithUnsettledRecordCommits(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range sessions {
		errs = append(errs, s.Recover(ctx, id))
	}
	return errors.Join(errs...)
}

// Recover settles one session's records whose own commit can no longer do it.
// A record whose cause has not cleared stays set aside, and a record of a live
// commit is left alone. The caller holds no writer lease.
func (s *Store) Recover(ctx context.Context, sessionID string) error {
	rows, err := s.queries.ListUnsettledRecordCommits(ctx, sessionID)
	if err != nil {
		return err
	}
	var errs []error
	for _, row := range rows {
		r := readRecord(row)
		var err error
		switch r.State {
		case Prepared:
			err = s.recoverPrepared(ctx, r)
		case Committed:
			err = s.recoverEnd(ctx, r)
		case Settled:
			// The query lists unsettled records only.
		}
		if err != nil && !errors.Is(err, errStale) {
			errs = append(errs, fmt.Errorf("record commit %s/%d: %w", r.OperationID, r.Position, err))
		}
	}
	return errors.Join(errs...)
}

// recoverPrepared asks the root what happened. Holding the root's writer lease
// proves that no live commit is between its root and its requests. The claim
// comes before the question, so an older answer can never decide.
func (s *Store) recoverPrepared(ctx context.Context, r Record) error {
	var root HeldRoot
	err := ErrRootUnbound
	if s.roots != nil {
		root, err = s.roots.HoldRoot(ctx, r.SessionID, r.RootID)
	}
	if errors.Is(err, ErrRootBusy) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		defer root.Release()
	}
	r, claimErr := s.claim(ctx, r)
	if claimErr != nil {
		return claimErr
	}
	if err != nil {
		return s.setAside(ctx, r, RootUnavailable)
	}
	verdict, err := root.Verdict(ctx, r.OperationID, r.RootGeneration)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return s.setAside(ctx, r, RootUnavailable)
	}
	switch verdict {
	case RootUntouched:
		return s.withdraw(ctx, r)
	case RootReplaced:
		return s.setAside(ctx, r, RootWasReplaced)
	case RootCommitted:
	default:
		return s.setAside(ctx, r, RootUnavailable)
	}
	if r.unreadable {
		return s.setAside(ctx, r, RequestsUnreadable)
	}
	r, err = s.decideCommit(ctx, r, nil)
	if err != nil {
		return s.setAsideService(ctx, r, err)
	}
	if r.State == Committed && !s.open(r) {
		return s.settleEnd(ctx, r)
	}
	return nil
}

// ErrRootUnbound reports a store with no way to open root files.
var ErrRootUnbound = errors.New("root files are not bound")

// open reports whether r's call is still running in this host. That call's End
// then settles the end part.
func (s *Store) open(r Record) bool {
	return r.holder == s.holder && s.leaveToCall(r.SessionID, r.ToolCallID)
}

func (s *Store) recoverEnd(ctx context.Context, r Record) error {
	if s.open(r) {
		return nil
	}
	r, err := s.claim(ctx, r)
	if err != nil {
		return err
	}
	return s.settleEnd(ctx, r)
}

func (s *Store) settleEnd(ctx context.Context, r Record) error {
	if r.unreadable {
		return s.setAside(ctx, r, RequestsUnreadable)
	}
	_, err := s.decideEnd(ctx, r)
	return s.setAsideService(ctx, r, err)
}

// setAsideService sets a record aside when its service is missing or cannot
// read what an earlier version prepared. Any other
// error leaves it as it was, to be tried again.
func (s *Store) setAsideService(ctx context.Context, r Record, err error) error {
	var missing *ServiceError
	if errors.As(err, &missing) {
		return s.setAside(ctx, r, ApplyUnavailable)
	}
	if errors.Is(err, ErrPreparedUnreadable) {
		return s.setAside(ctx, r, RequestsUnreadable)
	}
	return err
}

// claim takes a record over by raising its fence. Whoever held the older fence
// can no longer change it.
func (s *Store) claim(ctx context.Context, r Record) (Record, error) {
	err := one(s.queries.ClaimRecordCommit(ctx, db.ClaimRecordCommitParams{
		Holder: s.holder, SessionID: r.SessionID, OperationID: r.OperationID, Position: r.Position, State: string(r.State), Fence: r.fence,
	}))
	if err != nil {
		return r, err
	}
	r.holder = s.holder
	r.fence++
	return r, nil
}

func (s *Store) setAside(ctx context.Context, r Record, reason SetAside) error {
	if r.SetAside == reason {
		return nil
	}
	defer s.announce()
	return one(s.queries.SetAsideRecordCommit(ctx, db.SetAsideRecordCommitParams{
		SetAside: string(reason), SessionID: r.SessionID, OperationID: r.OperationID, Position: r.Position, State: string(r.State), Fence: r.fence,
	}))
}

// ErrNotSetAside reports a record that recovery can still settle, or that is
// already settled.
var ErrNotSetAside = errors.New("record commit is not set aside")

// Discard ends a record that was set aside, for a person who decided that its
// undecided requests must not run.
func (s *Store) Discard(ctx context.Context, k Key, by string) (Record, error) {
	r, found, err := fetch(ctx, s.queries, k)
	if err != nil {
		return Record{}, err
	}
	if !found || r.SetAside == "" {
		return Record{}, ErrNotSetAside
	}
	next := r
	next.State, next.SetAside = Settled, ""
	discarded := &Outcome{Status: StatusDiscarded, Reason: string(r.SetAside), By: by}
	if r.State == Prepared && r.commitPart {
		next.CommitOutcome = discarded
	}
	if r.endPart {
		next.EndOutcome = discarded
	}
	defer s.announce()
	if err := decide(ctx, s.queries, r, next); err != nil {
		return Record{}, err
	}
	return next, nil
}
