package workspace

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// QuotedNamespace is the command word for the namespace folder itself.
func QuotedNamespace(namespace string) string { return "\"$" + namespace + "\"" }

// Operand quotes the variable and the literal filename separately from any
// presentation markup. Only the registered command variable can expand.
func (f *Frame) Operand(rootID, label string) (shell, basename string, readOnly bool) {
	if f == nil {
		return "", "", false
	}
	for _, e := range f.entries {
		if e.root.ID != rootID || e.Label != label || e.root.Frozen || e.root.Unread != "" {
			continue
		}
		return recordrelations.QuotedOperand(f.namespace, e.Name), e.Name, e.root.ReadOnly
	}
	return "", "", false
}

// RecordsOperand is the command word for the session records.
func (f *Frame) RecordsOperand() string {
	if f == nil {
		return ""
	}
	return recordrelations.QuotedOperand(f.namespace, recordrelations.RecordsName)
}

func (e Entry) RootID() string { return e.root.ID }

// Unread reports that the entry's folder could not be checked at the capture.
func (e Entry) Unread() bool { return e.root.Unread != "" }

// Visible snapshots only current active identities and the records entry.
// Listing never opens the storage broker. Direct stat requires the
// additional dependency check. A database whose folder is being moved or
// could not be checked is listed and stays closed.
func (f *Frame) Visible(ctx context.Context) ([]Entry, error) {
	if f == nil {
		return nil, ErrUnavailable
	}
	entries := []Entry{f.records}
	for _, entry := range f.entries {
		if entry.root.Visible {
			entries = append(entries, entry)
		}
	}
	err := f.area.registry.WithInventory(ctx, func(inv Inventory) error {
		var keys []string
		for _, entry := range entries {
			err := f.authorize(ctx, inv, []string{entry.Key})
			if entry.root.Frozen || errors.Is(err, ErrFolderUnread) {
				continue
			}
			if err != nil {
				return err
			}
			keys = append(keys, entry.Key)
		}
		return f.guard(ctx, inv, keys, func() error { return nil })
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}
