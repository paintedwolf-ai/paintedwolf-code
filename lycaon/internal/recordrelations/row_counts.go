package recordrelations

import (
	"strconv"
	"strings"
)

// RowCountText is what a result says of the rows that a call wrote.
type RowCountText struct {
	Changed string `yaml:"changed"`
	Same    string `yaml:"same"`
}

// UnmatchedText is what a result says of a statement that wrote no row.
type UnmatchedText struct {
	Change string `yaml:"change"`
	Add    string `yaml:"add"`
}

// RowsChanged says how many rows of a relation a call changed, and how many
// already held what it asked for. It is empty when there are neither.
func RowsChanged(name Name, changed, same int) string {
	var parts []string
	for _, part := range []struct {
		text  string
		count int
	}{{rowCountText.Changed, changed}, {rowCountText.Same, same}} {
		if part.count > 0 {
			parts = append(parts, strings.NewReplacer("{relation}", string(name), "{count}", strconv.Itoa(part.count)).Replace(part.text))
		}
	}
	return strings.Join(parts, "; ")
}

// Unmatched says that a statement of form succeeded on a relation and wrote no
// row, with the query for the rows that an UPDATE or DELETE could have meant.
func Unmatched(rel Relation, form WriteFormKind) string {
	text, verb := unmatchedText.Change, "UPDATE"
	switch form {
	case WriteFormInsert, WriteFormInsertSelect:
		text = unmatchedText.Add
	case WriteFormDelete:
		verb = "DELETE FROM"
	case WriteFormUpdate:
	}
	query := `sqlite3 "$db/` + RecordsName + `" "SELECT * FROM ` + string(rel.Name) + ` LIMIT 20"`
	return strings.NewReplacer("{form}", verb, "{relation}", string(rel.Name), "{query}", query).Replace(text)
}
