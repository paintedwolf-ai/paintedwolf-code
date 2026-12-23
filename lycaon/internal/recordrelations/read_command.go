package recordrelations

import (
	"fmt"
	"slices"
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
			where[i] = fmt.Sprintf("%s = %d", rel.ReadColumns.Identity[i], v)
		case string:
			if v == "" || strings.ContainsAny(v, "'\"\\$`\x00") {
				return ""
			}
			where[i] = fmt.Sprintf("%s = '%s'", rel.ReadColumns.Identity[i], v)
		default:
			return ""
		}
	}
	columns := slices.Concat(rel.ReadColumns.Identity, rel.ReadColumns.Content)
	return fmt.Sprintf(`sqlite3 -readonly "$db/records.db" "SELECT %s FROM %s WHERE %s"`, strings.Join(columns, ", "), rel.Name, strings.Join(where, " AND "))
}
