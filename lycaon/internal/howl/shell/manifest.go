package shell

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

// maxObjects bounds the tables, views and indexes one database may hold.
const maxObjects = 256

func quote(name string) string { return "\"" + strings.ReplaceAll(name, "\"", "\"\"") + "\"" }

func storedLayout() map[string]string {
	layout := map[string]string{}
	for _, ddl := range strings.Split(privateSchema, ";") {
		if ddl = strings.TrimSpace(ddl); ddl != "" {
			name, _, _ := strings.Cut(strings.TrimPrefix(ddl, "CREATE TABLE "), "(")
			layout[name] = ddl
		}
	}
	return layout
}

func layoutDigest() string {
	layout := storedLayout()
	hash := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(layout)) {
		_, _ = fmt.Fprintf(hash, "%s\x00", layout[name])
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

// derivedLayout is the relations and views the host declares in a database.
// They hold no data. A writable open brings them up to date, and until then a
// reader sees the ones the database was last given.
func (s *workspaceStore) derivedLayout(alias string) map[string]string {
	layout := map[string]string{}
	for _, o := range s.policy.Objects {
		if s.leases[alias].Records {
			if o.Kind == schema.Record && o.Records {
				layout[o.Name] = o.PhysicalSQL()
			}
		} else if !o.Records && (o.Kind == schema.Graph || o.Kind == schema.Record || o.Kind == schema.View) {
			if s.policy.IsSavedOverride(alias, o.Name) {
				continue
			}
			layout[o.Name] = o.PhysicalSQL()
		}
	}
	return layout
}

// hostRelation reports a virtual table of the host's own modules.
func hostRelation(name, sql string) bool {
	for _, kind := range []schema.Kind{schema.Graph, schema.Record} {
		if sql == (schema.Object{Name: name, Kind: kind}).PhysicalSQL() {
			return true
		}
	}
	return false
}

// refreshDerived replaces the host's declarations by the current ones.
func (s *workspaceStore) refreshDerived(ctx context.Context) error {
	present, err := s.presentDerived(ctx, "main")
	if err != nil {
		return err
	}
	current := s.derivedLayout("main")
	for _, name := range slices.Sorted(maps.Keys(present)) {
		if current[name] == present[name] {
			continue
		}
		kind := "TABLE"
		if !hostRelation(name, present[name]) {
			kind = "VIEW"
		}
		if _, err := s.c.ExecContext(ctx, "DROP "+kind+" main."+quote(name)); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(current)) {
		if current[name] == present[name] {
			continue
		}
		if _, err := s.c.ExecContext(ctx, qualifyDDL("main", current[name])); err != nil {
			return err
		}
	}
	return nil
}

func (s *workspaceStore) presentDerived(ctx context.Context, alias string) (map[string]string, error) {
	// #nosec G202 -- Only the quoted schema alias varies.
	rows, err := s.c.QueryContext(ctx, "SELECT name,sql FROM "+quote(alias)+".sqlite_schema WHERE sql IS NOT NULL AND name NOT IN (SELECT name FROM "+quote(alias)+".howl_objects)")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	stored, present := storedLayout(), map[string]string{}
	for rows.Next() {
		var name, sql string
		if err := rows.Scan(&name, &sql); err != nil {
			return nil, err
		}
		if _, ok := stored[name]; !ok && (hostRelation(name, sql) || strings.HasPrefix(sql, "CREATE VIEW ")) {
			present[name] = sql
		}
	}
	return present, rows.Err()
}

func (s *workspaceStore) derivedCurrent(ctx context.Context) (bool, error) {
	present, err := s.presentDerived(ctx, "main")
	return err == nil && maps.Equal(present, s.derivedLayout("main")), err
}

// qualifyDDL names the schema a host declaration is created in.
func qualifyDDL(alias, ddl string) string {
	for _, prefix := range []string{"CREATE TABLE ", "CREATE VIRTUAL TABLE ", "CREATE VIEW "} {
		if rest, ok := strings.CutPrefix(ddl, prefix); ok {
			return prefix + quote(alias) + "." + rest
		}
	}
	return ""
}

func (s *workspaceStore) validateSchema(ctx context.Context, alias string) error {
	if err := s.checkVersion(ctx, alias); err != nil {
		return err
	}
	// Clear prior saved-override entries for this alias before re-scanning.
	foldedAlias := admit.Fold(alias)
	for obj := range s.policy.SavedOverrides {
		if obj.DB == foldedAlias {
			delete(s.policy.SavedOverrides, obj)
		}
	}
	required := storedLayout()
	// #nosec G202 -- Only the quoted schema alias varies.
	rows, err := s.c.QueryContext(ctx, "SELECT type,name,sql FROM "+quote(alias)+".sqlite_schema WHERE sql IS NOT NULL")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	users, views := map[string]string{}, map[string]bool{}
	for rows.Next() {
		var kind, name, sql string
		if err := rows.Scan(&kind, &name, &sql); err != nil {
			return err
		}
		if expected, ok := required[name]; ok {
			if sql != expected {
				return fail(Recovery, "changed system declaration")
			}
			delete(required, name)
			continue
		}
		if name == "sqlite_sequence" && kind == "table" || kind == "table" && hostRelation(name, sql) {
			continue
		}
		if kind == "view" {
			// Either the host's or one with a record of its evidence.
			views[name] = true
		}
		folded := admit.Fold(name)
		// A stored database created before a host relation was added (such as
		// lines) may already hold a saved user table or view with that name in
		// howl_objects. Preserve it without data loss; internal prefixes stay forbidden.
		forbiddenName := s.policy.SystemName(folded) || (kind != "table" && kind != "view" && s.policy.Reserved(folded))
		if (kind != "table" && kind != "view" && kind != "index" && kind != "trigger") || forbiddenName || strings.HasPrefix(strings.ToUpper(sql), "CREATE VIRTUAL TABLE") {
			return fail(Recovery, "invalid workspace declaration")
		}
		users[name] = kind
		if len(users) > maxObjects {
			return reached(hardening.BoundObjects, maxObjects)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(required) != 0 {
		return fail(Recovery, "incomplete workspace schema")
	}
	// #nosec G202 -- Only the quoted schema alias varies.
	metadata, err := s.c.QueryContext(ctx, "SELECT name,kind FROM "+quote(alias)+".howl_objects")
	if err != nil {
		return err
	}
	defer func() { _ = metadata.Close() }()
	for metadata.Next() {
		var name, kind string
		if err := metadata.Scan(&name, &kind); err != nil {
			return err
		}
		if kind == "" || users[name] != kind {
			return fail(Recovery, "unmatched investigation metadata")
		}
		folded := admit.Fold(name)
		if s.policy.Objects[folded].Kind != 0 {
			if s.policy.SavedOverrides == nil {
				s.policy.SavedOverrides = map[admit.Object]bool{}
			}
			s.policy.SavedOverrides[admit.Object{DB: foldedAlias, Name: folded}] = true
		}
		delete(users, name)
	}
	if err := metadata.Err(); err != nil {
		return err
	}
	for name := range users {
		// A view without a record is one an earlier or later host declared.
		if !views[name] {
			return fail(Recovery, "missing investigation evidence")
		}
	}
	return nil
}
