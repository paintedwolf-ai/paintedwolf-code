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

// Read decodes stored rows. It returns those it could read and, as the error,
// an ItemError for each of the others.
func Read[R, T any](kind string, rows []R, id func(R) string, decode func(R) (T, error)) ([]T, error) {
	unread := Items{Kind: kind}
	out := make([]T, 0, len(rows))
	for _, row := range rows {
		item, err := decode(row)
		if err != nil {
			unread.Fail(id(row), err)
			continue
		}
		out = append(out, item)
	}
	return out, unread.Err()
}

// EachListed settles the items that list could read and reports them together
// with those it could not.
func EachListed[T any](ctx context.Context, kind string, list func(context.Context) ([]T, error), id func(T) string, settle func(context.Context, T) error) error {
	items, err := list(ctx)
	if _, fault := SplitItems(err); fault != nil {
		return err
	}
	return errors.Join(err, Each(ctx, kind, items, id, settle))
}

// EachPage settles the items of every page. page lists, in the order of their
// IDs, items after the one it is given, and may return an ItemError for each that
// it could not read. An item that fails stays listed, so the next page starts
// after the last ID seen and not at the first open item.
func EachPage[T any](ctx context.Context, kind string, page func(ctx context.Context, after string) ([]T, error), id func(T) string, settle func(context.Context, T) error) error {
	pass := Items{Kind: kind}
	after := ""
	for {
		items, err := page(ctx, after)
		unread, fault := SplitItems(err)
		if fault != nil || len(items)+len(unread) == 0 {
			return errors.Join(pass.Err(), err)
		}
		if err != nil {
			pass.failed = append(pass.failed, err)
		}
		for _, item := range items {
			if err := pass.Settle(ctx, id(item), func(ctx context.Context) error { return settle(ctx, item) }); err != nil {
				return errors.Join(pass.Err(), err)
			}
		}
		for _, item := range unread {
			after = max(after, item.ID)
		}
		if len(items) != 0 {
			after = max(after, id(items[len(items)-1]))
		}
	}
}

// Self is the ID of an item that is listed by its ID alone.
func Self(id string) string { return id }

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
