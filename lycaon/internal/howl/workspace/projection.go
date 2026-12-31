package workspace

import (
	"context"
	"errors"
	"strings"
)

// LiteralOperand identifies a virtual database in Python without shell quoting.
// The caller supplies the current frame namespace and an authorized entry name.
func LiteralOperand(namespace, basename string) string {
	return "$" + namespace + "/" + basename
}

// QuotedOperand is the command word for a database: the namespace variable
// expands and the filename stays literal.
func QuotedOperand(namespace, basename string) string {
	suffix := strings.NewReplacer("\\", "\\\\", "$", "\\$", "\x60", "\\\x60", "\"", "\\\"").Replace(basename)
	return "\"" + LiteralOperand(namespace, suffix) + "\""
}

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
		return QuotedOperand(f.namespace, e.Name), e.Name, e.root.ReadOnly
	}
	return "", "", false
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
