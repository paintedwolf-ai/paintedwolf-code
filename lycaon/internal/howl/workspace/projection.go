package workspace

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// QuotedNamespace is the command word for the namespace folder itself.
func QuotedNamespace(namespace string) string { return "\"$" + namespace + "\"" }

// Operand quotes the variable and the literal filename separately from any
// presentation markup. Only the registered command variable can expand. The
// records entry has neither root nor label.
func (f *Frame) Operand(rootID, label string) (shell, basename string, readOnly bool) {
	if f == nil {
		return "", "", false
	}
	for _, e := range f.databases() {
		if e.root.ID == rootID && e.Label == label && !e.root.Frozen && e.root.Unread == "" {
			return f.operand(e), e.Name, e.records || e.root.ReadOnly
		}
	}
	return "", "", false
}

// ListsFolder reports whether Operand names the database of any folder.
func (f *Frame) ListsFolder() bool {
	return f != nil && slices.ContainsFunc(f.entries, func(e Entry) bool { return !e.root.Frozen && e.root.Unread == "" })
}

// FolderOperands are the command words for the databases of the folders that
// can be opened, in folder order.
func (f *Frame) FolderOperands() []string {
	if f == nil {
		return nil
	}
	var out []string
	for _, e := range f.entries {
		if operand := f.operand(e); operand != "" {
			out = append(out, operand)
		}
	}
	return out
}

// UpcomingFolderOperands returns the expected command words for each folder
// database before a worker opens its database frame.
func UpcomingFolderOperands(inv Inventory) []string {
	ns := inv.AvailableNamespace()
	seen := make(map[string]bool, len(inv.Roots))
	var out []string
	for _, r := range inv.Roots {
		if r.Frozen || r.Unread != "" {
			continue
		}
		stem, err := rootStem(r.Label, r.ID)
		if err != nil || stem == "" || strings.EqualFold(stem, RecordsName) || strings.EqualFold(stem+".db", RecordsName) {
			continue
		}
		name := stem + ".db"
		lower := strings.ToLower(name)
		if seen[lower] {
			continue
		}
		seen[lower] = true
		out = append(out, recordrelations.QuotedOperand(ns, name))
	}
	return out
}

// RecordsOperand is the command word for the session records.
func (f *Frame) RecordsOperand() string {
	if f == nil {
		return ""
	}
	return f.operand(f.records)
}

// RootOperands are the command words for the databases of the folders that can be
// opened, by root id.
func (f *Frame) RootOperands() map[string]string {
	out := map[string]string{}
	if f == nil {
		return out
	}
	for _, e := range f.entries {
		if operand := f.operand(e); operand != "" && e.root.ID != "" {
			out[e.root.ID] = operand
		}
	}
	return out
}

// Served returns the database that a lease's key names, and the command word
// that opens it, or no word while the database cannot be opened.
func (f *Frame) Served(key string) (entry Entry, operand string, ok bool) {
	for _, e := range f.databases() {
		if key != "" && e.Key == key {
			return e, f.operand(e), true
		}
	}
	return Entry{}, "", false
}

func (f *Frame) operand(e Entry) string {
	if e.root.Frozen || e.root.Unread != "" {
		return ""
	}
	return recordrelations.QuotedOperand(f.namespace, e.Name)
}

func (e Entry) RootID() string { return e.root.ID }

// Unread reports that the entry's folder could not be checked at the capture.
func (e Entry) Unread() bool { return e.root.Unread != "" }

// ReadOnly reports whether this view may only read the root.
func (e Entry) ReadOnly() bool { return e.root.ReadOnly }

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
			if entry.root.Frozen && errors.Is(err, ErrMoving) || errors.Is(err, ErrFolderUnread) {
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
