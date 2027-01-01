package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

// SavedObject is one of the user's own tables or views in a root database.
type SavedObject struct {
	Schema, Name string
	View         bool
	// Digest identifies a view's definition. It is empty for a table.
	Digest string
	// Keys are the column sets that identify one row of a table.
	Keys    [][]string
	Columns map[string]string
}

// SavedObject returns a table or view as it is defined now, or false when the
// database has none of that name.
func (r *Reader) SavedObject(alias, name string) (SavedObject, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return SavedObject{}, false, fail(Admission, "reader unavailable")
	}
	found, ok, err := r.s.store.savedRead(r.ctx, admit.Object{DB: admit.Fold(alias), Name: admit.Fold(name)})
	if err != nil {
		return SavedObject{}, false, &diagnostic{err}
	}
	return found, ok, nil
}

// Generation returns the commit count of an attached root database when this
// connection opened it.
func (r *Reader) Generation(alias string) (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil {
		return 0, false
	}
	generation, ok := r.s.store.generations[alias]
	return generation, ok
}

// savedRead finds the user object a read names. Without a schema it searches
// as SQLite does: main, then each attached database.
func (s *workspaceStore) savedRead(ctx context.Context, read admit.Object) (SavedObject, bool, error) {
	aliases := []string{read.DB}
	if read.DB == "" {
		aliases = []string{"main"}
		for _, alias := range slices.Sorted(maps.Keys(s.policy.Schemas)) {
			if alias != "main" && alias != "temp" && alias != schema.CatalogSchema {
				aliases = append(aliases, alias)
			}
		}
	}
	for _, alias := range aliases {
		if alias == "temp" || alias == schema.CatalogSchema || !s.policy.Schemas[alias] || s.policy.Sourceless[alias] || s.policy.Object(alias, read.Name).Kind != 0 {
			continue
		}
		var kind, definition string
		err := s.c.QueryRowContext(ctx, "SELECT type,coalesce(sql,'') FROM "+quote(alias)+".sqlite_schema WHERE name=? COLLATE NOCASE AND type<>'trigger'", read.Name).Scan(&kind, &definition)
		if errors.Is(err, sql.ErrNoRows) || err == nil && kind == "index" {
			continue
		}
		if err != nil {
			return SavedObject{}, false, err
		}
		found := SavedObject{Schema: alias, Name: strings.ToLower(read.Name), View: kind == "view"}
		if found.View {
			sum := sha256.Sum256([]byte(definition))
			found.Digest = hex.EncodeToString(sum[:])
			return found, true, nil
		}
		found.Columns = make(map[string]string)
		found.Keys, err = s.rowKeys(ctx, alias, read.Name, found.Columns)
		return found, err == nil, err
	}
	return SavedObject{}, false, nil
}

// rowKeys lists the primary key and the unique indexes that hold for every
// row. SQLite allows repeated NULLs, so a nullable column proves nothing. A
// primary key without an index of its own is the rowid, which is never NULL.
func (s *workspaceStore) rowKeys(ctx context.Context, alias, table string, definitions map[string]string) (keys [][]string, err error) {
	rows, err := s.c.QueryContext(ctx, `SELECT lower(name), pk, hidden || ':' || "notnull" || ':' || lower(type), "notnull" OR pk AND NOT EXISTS (SELECT 1 FROM pragma_index_list(?1,?2) WHERE origin='pk') FROM pragma_table_xinfo(?1,?2) ORDER BY pk`, table, alias)
	if err != nil {
		return nil, err
	}
	always := map[string]bool{}
	var primary []string
	for rows.Next() {
		var name, definition string
		var position int
		var present bool
		if err := rows.Scan(&name, &position, &definition, &present); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		definitions[name] = definition
		always[name] = present
		if position > 0 {
			primary = append(primary, name)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	indexes := map[string][]string{}
	rows, err = s.c.QueryContext(ctx, `SELECT l.name, coalesce(lower(c.name),'') FROM pragma_index_list(?1,?2) AS l JOIN pragma_index_info(l.name,?2) AS c WHERE l."unique" AND NOT l.partial ORDER BY l.name, c.seqno`, table, alias)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var index, column string
		if err := rows.Scan(&index, &column); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		indexes[index] = append(indexes[index], column)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	candidates := [][]string{primary}
	for _, index := range slices.Sorted(maps.Keys(indexes)) {
		candidates = append(candidates, indexes[index])
	}
	for _, columns := range candidates {
		if len(columns) > 0 && !slices.ContainsFunc(columns, func(c string) bool { return !always[c] }) {
			keys = append(keys, columns)
		}
	}
	// Equivalent indexes can have different names after a table rebuild.
	slices.SortFunc(keys, slices.Compare[[]string])
	return slices.CompactFunc(keys, slices.Equal[[]string]), nil
}
