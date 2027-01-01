package bootrecovery

import (
	"context"
	"errors"
	"fmt"
)

// ItemError is one session, project, file or operation that recovery could not
// settle. Its stored state stays, so the next start or its next use tries again.
type ItemError struct {
	Kind string
	ID   string
	Err  error
}

func (e *ItemError) Error() string { return fmt.Sprintf("recover %s %s: %v", e.Kind, e.ID, e.Err) }

func (e *ItemError) Unwrap() error { return e.Err }

// Items collects the failures of a pass over items that settle independently.
type Items struct {
	Kind   string
	failed []error
}

// Fail records an item that could not be settled.
func (i *Items) Fail(id string, err error) {
	if err == nil {
		return
	}
	i.failed = append(i.failed, &ItemError{Kind: i.Kind, ID: id, Err: err})
}

// Settle runs one item and records its failure. It returns an error only when
// ctx has ended, which stops the pass.
func (i *Items) Settle(ctx context.Context, id string, settle func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := settle(ctx)
	if ended := ctx.Err(); err != nil && ended != nil {
		return ended
	}
	i.Fail(id, err)
	return nil
}

// Err returns the recorded failures.
func (i *Items) Err() error { return errors.Join(i.failed...) }

// Each settles every item. One item's failure never keeps the others from being
// settled; the returned error holds each of them.
func Each[T any](ctx context.Context, kind string, items []T, id func(T) string, settle func(context.Context, T) error) error {
	pass := Items{Kind: kind}
	for _, item := range items {
		if err := pass.Settle(ctx, id(item), func(ctx context.Context) error { return settle(ctx, item) }); err != nil {
			return errors.Join(pass.Err(), err)
		}
	}
	return pass.Err()
}

// SplitItems separates the items that failed from a fault of the step itself.
func SplitItems(err error) ([]*ItemError, error) {
	if err == nil {
		return nil, nil
	}
	if item, ok := err.(*ItemError); ok { //nolint:errorlint // The tree is walked here; errors.As would skip its other branches.
		return []*ItemError{item}, nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var items []*ItemError
		var faults []error
		for _, member := range joined.Unwrap() {
			found, fault := SplitItems(member)
			items = append(items, found...)
			faults = append(faults, fault)
		}
		return items, errors.Join(faults...)
	}
	return nil, err
}
