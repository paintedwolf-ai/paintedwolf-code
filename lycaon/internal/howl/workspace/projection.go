package workspace

import (
	"context"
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
// presentation markup. Only the registered command variable can expand. The
// records entry has neither root nor label.
func (f *Frame) Operand(rootID, label string) (shell, basename string, readOnly bool) {
	if f == nil {
		return "", "", false
	}
	for _, e := range f.databases() {
		if e.root.ID == rootID && e.Label == label && !e.root.Frozen {
			return f.operand(e), e.Name, e.records || e.root.ReadOnly
		}
	}
	return "", "", false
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
	if e.root.Frozen {
		return ""
	}
	return QuotedOperand(f.namespace, e.Name)
}

func (e Entry) RootID() string { return e.root.ID }

// Visible snapshots only current active identities and the records entry.
// Listing never opens the storage broker. Direct stat requires the
// additional dependency check.
func (f *Frame) Visible(ctx context.Context) ([]Entry, error) {
	if f == nil {
		return nil, ErrUnavailable
	}
	keys := []string{f.records.Key}
	entries := []Entry{f.records}
	for _, entry := range f.entries {
		if !entry.root.Visible || entry.root.Frozen {
			continue
		}
		entries = append(entries, entry)
		keys = append(keys, entry.Key)
	}
	if err := f.Guard(ctx, keys, func() error { return nil }); err != nil {
		return nil, err
	}
	return entries, nil
}
