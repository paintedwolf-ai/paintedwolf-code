package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// RootAuthority names what a review was given for: one naming of a root, its
// folder and the caller. The registry advances the epoch when a root is
// renamed or moved, and never reuses one.
type RootAuthority struct {
	Epoch       uint64
	Path, Actor string
}

func (a RootAuthority) String() string {
	return fmt.Sprintf("%d/%q/%q", a.Epoch, a.Path, a.Actor)
}

func parseRootAuthority(s string) (a RootAuthority, ok bool) {
	n, err := fmt.Sscanf(s, "%d/%q/%q", &a.Epoch, &a.Path, &a.Actor)
	return a, err == nil && n == 3
}

// retiredReview is a record made before the root was last renamed or moved.
// It can never be approved again, but an effect it started must still be
// settled, and the request that made it may still ask for its outcome.
type retiredReview struct {
	plan, state, authority string
	sameActor              bool
}

func (r *Reviews) retired(ctx context.Context, tx *sql.Tx) (out []retiredReview, err error) {
	current, ok := parseRootAuthority(r.entry.root.Authority)
	if !ok {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT plan,state,authority FROM reviews WHERE owner=? AND authority<>? ORDER BY rowid", r.entry.Key, r.entry.root.Authority)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var item retiredReview
		if err := rows.Scan(&item.plan, &item.state, &item.authority); err != nil {
			return nil, ErrUnavailable
		}
		prior, ok := parseRootAuthority(item.authority)
		if !ok || prior.Epoch >= current.Epoch {
			continue
		}
		item.sameActor = prior.Actor == current.Actor
		out = append(out, item)
	}
	return out, rows.Err()
}

func (r *Reviews) listRetired(ctx context.Context) (items []retiredReview, err error) {
	err = r.access(ctx, false, func(tx *sql.Tx) error {
		items, err = r.retired(ctx, tx)
		return err
	})
	return items, err
}

// recoverRetired settles this caller's unfinished records under the authority
// that started them. It reads what was published and publishes nothing.
func (r *Reviews) recoverRetired(ctx context.Context) error {
	items, err := r.listRetired(ctx)
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.sameActor && (item.state == "applying" || item.state == "partial") {
			if err := r.adopt(ctx, item); err != nil && !errors.Is(err, ErrBusy) {
				return err
			}
		}
	}
	return nil
}

// adoptRetired lets a request find its own record, and the plan it applies,
// after a rename.
func (r *Reviews) adoptRetired(ctx context.Context, in relation.Intent) error {
	items, err := r.listRetired(ctx)
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.plan == in.PlanID || in.Apply != nil && item.sameActor && item.plan == in.Apply.PlanID {
			if err := r.adopt(ctx, item); err != nil {
				return err
			}
		}
	}
	return nil
}

// adopt moves one record to the current authority. A proposal awaiting a
// decision is dropped, so the request is proposed again under the new name.
func (r *Reviews) adopt(ctx context.Context, item retiredReview) error {
	original := *r
	original.entry.root.Authority = item.authority
	original.release = nil
	defer original.Close()
	record, err := original.get(ctx, item.plan)
	if err != nil {
		return err
	}
	// An apply request has no effect of its own. Its outcome is its plan's.
	if record.State == "applying" && record.Intent.Apply == nil {
		if r.observe == nil {
			return nil
		}
		if record, err = original.Reconcile(ctx, item.plan, record.Digest, r.observe); err != nil {
			return err
		}
	}
	if record.State == "ready" || record.State == "canceled" {
		return r.access(ctx, true, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM reviews WHERE plan=? AND owner=? AND authority=?", item.plan, r.entry.Key, item.authority)
			return err
		})
	}
	if record.Digest != "" {
		wire, err := record.proposalWire()
		if err != nil {
			return ErrUnavailable
		}
		record.Digest = opaque(r.entry.Key, r.entry.root.Authority, string(wire))
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return ErrUnavailable
	}
	return r.access(ctx, true, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE reviews SET authority=?,payload=? WHERE plan=? AND owner=? AND authority=?",
			r.entry.root.Authority, payload, item.plan, r.entry.Key, item.authority)
		return err
	})
}

// discardRetired makes room for new records. Saved requests are delivered
// before a database accepts another, so none still needs these outcomes.
func (r *Reviews) discardRetired(ctx context.Context, tx *sql.Tx) error {
	items, err := r.retired(ctx, tx)
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.state == "pending" || item.state == "applying" || item.state == "partial" {
			continue
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM reviews WHERE plan=? AND owner=? AND authority=?", item.plan, r.entry.Key, item.authority); err != nil {
			return ErrUnavailable
		}
	}
	return nil
}
