package recordrelations

import "strings"

const (
	// RecordsName is the reserved database that holds session records.
	RecordsName = "records.db"
	// DefaultNamespace is the shell variable of the databases, unless a folder
	// already uses it.
	DefaultNamespace = "db"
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
