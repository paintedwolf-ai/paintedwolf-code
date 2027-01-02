package recordrelations

import (
	"slices"
	"strconv"
	"strings"
)

// ReadRowCommand is the sqlite3 command that reads one row of a relation whole,
// with the identity and content its read columns name. It is empty for a
// relation without read columns or an identity value that needs quoting.
func ReadRowCommand(rel Relation, identity ...any) string {
	if !rel.ReadColumns.Declared() || rel.Database != RecordsDatabase || len(identity) != len(rel.ReadColumns.Identity) {
		return ""
	}
	where := make([]string, len(identity))
	for i, value := range identity {
		switch v := value.(type) {
		case int64:
			where[i] = rel.ReadColumns.Identity[i] + " = " + strconv.FormatInt(v, 10)
		case string:
			if v == "" || strings.ContainsAny(v, "'\"\\$`\x00") {
				return ""
			}
			where[i] = rel.ReadColumns.Identity[i] + " = '" + v + "'"
		default:
			return ""
		}
	}
	columns := slices.Concat(rel.ReadColumns.Identity, rel.ReadColumns.Content)
	query := "SELECT " + strings.Join(columns, ", ") + " FROM " + string(rel.Name) + " WHERE " + strings.Join(where, " AND ")
	return `sqlite3 -readonly "$db/records.db" "` + query + `"`
}

// UnreadNotesCommand is the sqlite3 command with which a worker reads the notes
// its coordinator left it. Its columns are those a read counts by.
func UnreadNotesCommand() string {
	return `sqlite3 -readonly "$db/records.db" "SELECT worker_id, seq, reply_to, text FROM worker_rounds WHERE unread AND from_actor = 'coordinator' ORDER BY seq"`
}
