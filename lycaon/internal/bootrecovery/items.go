package bootrecovery

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// ItemKind is what a recovery settles one at a time.
type ItemKind string

const (
	ItemApproval       ItemKind = "approval"
	ItemChatPermission ItemKind = "chat_permission"
	ItemChat           ItemKind = "chat"
	ItemPrompt         ItemKind = "prompt"
	ItemHomeStart      ItemKind = "home_start"
	ItemProject        ItemKind = "project"
	ItemFileChange     ItemKind = "file_change"
	ItemDocument       ItemKind = "document"
	ItemRewind         ItemKind = "rewind"
	ItemWorker         ItemKind = "worker"
	ItemWorkflow       ItemKind = "workflow"
	ItemWait           ItemKind = "wait"
	ItemWatch          ItemKind = "watch"
	ItemExtension      ItemKind = "extension"
)

// AllItemKinds returns every declared ItemKind.
func AllItemKinds() []ItemKind {
	return []ItemKind{
		ItemApproval,
		ItemChatPermission,
		ItemChat,
		ItemPrompt,
		ItemHomeStart,
		ItemProject,
		ItemFileChange,
		ItemDocument,
		ItemRewind,
		ItemWorker,
		ItemWorkflow,
		ItemWait,
		ItemWatch,
		ItemExtension,
	}
}

// ItemError is one item a recovery left as it was. The next start tries it again.
type ItemError struct {
	Kind ItemKind
	ID   string
	Err  error
}

func (e *ItemError) Error() string { return fmt.Sprintf("%s %s: %v", e.Kind, e.ID, e.Err) }

func (e *ItemError) Unwrap() error { return e.Err }

// Items collects what a recovery could not settle while it goes on with the rest. An item counts
// once.
type Items struct{ left []*ItemError }

// Settled records err as the failure of one item. It returns an error only when err is non-nil
// and ctx has ended, which ends the recovery and says nothing about the item.
func (i *Items) Settled(ctx context.Context, kind ItemKind, id string, err error) error {
	if err == nil {
		return nil
	}
	if ended := ctx.Err(); ended != nil {
		return ended
	}
	i.add(&ItemError{Kind: kind, ID: id, Err: err})
	return nil
}

func (i *Items) add(item *ItemError) {
	if !i.Has(item.Kind, item.ID) {
		i.left = append(i.left, item)
	}
}

// Has reports whether an item stayed unsettled.
func (i *Items) Has(kind ItemKind, id string) bool {
	return slices.ContainsFunc(i.left, func(item *ItemError) bool { return item.Kind == kind && item.ID == id })
}

// Listed takes the items that a list could not read and returns what failed the list itself.
func (i *Items) Listed(err error) error {
	unread, failed := splitItems(err)
	for _, item := range unread {
		i.add(item)
	}
	return failed
}

// NextPage reports whether a list of the unsettled items, read a page at a time from its start, has
// more to settle after a pass that listed and settled this many. Items that stay fill the start of
// the next page, so a page full of them hides the rest, which is an error.
func (i *Items) NextPage(size, listed, settled int) (bool, error) {
	if settled > 0 {
		return listed >= size || len(i.left) > 0, nil
	}
	if listed >= size {
		return false, fmt.Errorf("%d rows stay unsettled and hide the ones after them", listed)
	}
	return false, nil
}

// Err joins the items that stayed unsettled.
func (i *Items) Err() error {
	errs := make([]error, 0, len(i.left))
	for _, item := range i.left {
		errs = append(errs, item)
	}
	return errors.Join(errs...)
}

// splitItems separates the items that err joins from what failed the recovery itself.
func splitItems(err error) ([]*ItemError, error) {
	if err == nil {
		return nil, nil
	}
	if item, ok := err.(*ItemError); ok { //nolint:errorlint // A wrapped item error is not an item's own.
		return []*ItemError{item}, nil
	}
	joined, ok := err.(interface{ Unwrap() []error }) //nolint:errorlint // Only a join lists several failures.
	if !ok {
		return nil, err
	}
	var items []*ItemError
	var whole []error
	for _, member := range joined.Unwrap() {
		more, rest := splitItems(member)
		items = append(items, more...)
		if rest != nil {
			whole = append(whole, rest)
		}
	}
	return items, errors.Join(whole...)
}
