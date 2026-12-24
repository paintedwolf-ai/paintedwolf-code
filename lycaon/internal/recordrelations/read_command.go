package recordrelations

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// JoinIdentity encodes one row's identity values as a single key.
func JoinIdentity(parts ...string) string {
	escaped := make([]string, len(parts))
	for i, part := range parts {
		escaped[i] = url.PathEscape(part)
	}
	return strings.Join(escaped, "/")
}

// SplitIdentity decodes a key JoinIdentity made for a relation's read columns.
func (r Relation) SplitIdentity(identity string) ([]string, bool) {
	parts := strings.Split(identity, "/")
	if len(parts) != len(r.ReadColumns.Identity) {
		return nil, false
	}
	for i, part := range parts {
		value, err := url.PathUnescape(part)
		if err != nil || value == "" {
			return nil, false
		}
		parts[i] = value
	}
	return parts, true
}

// ReadRowCommand is the sqlite3 command that reads one row of a relation whole,
// with the identity and content its read columns name. It is empty for a
// relation without read columns or an identity value that needs quoting.
func ReadRowCommand(rel Relation, identity ...string) string {
	if !rel.ReadColumns.Declared() || rel.Database != RecordsDatabase || len(identity) != len(rel.ReadColumns.Identity) {
		return ""
	}
	where := make([]string, len(identity))
	for i, value := range identity {
		if value == "" || strings.ContainsAny(value, "'\"\\$`\x00") {
			return ""
		}
		where[i] = rel.ReadColumns.Identity[i] + " = '" + value + "'"
		if number, err := strconv.ParseInt(value, 10, 64); err == nil && strconv.FormatInt(number, 10) == value {
			where[i] = rel.ReadColumns.Identity[i] + " = " + value
		}
	}
	columns := slices.Concat(rel.ReadColumns.Identity, rel.ReadColumns.Content)
	query := "SELECT " + strings.Join(columns, ", ") + " FROM " + string(rel.Name) + " WHERE " + strings.Join(where, " AND ")
	return `sqlite3 -readonly "$db/records.db" "` + query + `"`
}
