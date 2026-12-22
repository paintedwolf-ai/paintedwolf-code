package shell

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

func (s *workspaceStore) validateSchema(ctx context.Context, alias string) error {
	required := map[string]string{}
	version, err := s.catalogVersion(ctx, alias)
	if err != nil {
		return err
	}
	if version == catalogVersion {
		required["howl_affected"] = affectedSchema
	}
	// The records entry holds only the private schema.
	for _, o := range s.policy.Objects {
		if s.leases[alias].Records {
			if o.Kind == schema.Record && o.Records {
				required[o.Name] = o.PhysicalSQL()
			}
		} else if !o.Records && (o.Kind == schema.Graph || o.Kind == schema.Record || o.Kind == schema.Intent || o.Kind == schema.View) {
			required[o.Name] = o.PhysicalSQL()
		}
	}
	for _, ddl := range strings.Split(privateSchema, ";") {
		ddl = strings.TrimSpace(ddl)
		if ddl == "" {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(ddl, "CREATE TABLE "), "(")
		required[name] = ddl
	}
	if err := s.checkpointLayout(ctx, alias, required); err != nil {
		return err
	}
	// #nosec G202 -- Only the quoted schema alias varies.
	rows, err := s.c.QueryContext(ctx, "SELECT type,name,sql FROM "+quote(alias)+".sqlite_schema WHERE sql IS NOT NULL")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	users := map[string]string{}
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
		if name == "sqlite_sequence" && kind == "table" {
			continue
		}
		if (kind != "table" && kind != "view" && kind != "index") || s.policy.Reserved(admit.Fold(name)) || strings.HasPrefix(strings.ToUpper(sql), "CREATE VIRTUAL TABLE") {
			return fail(Recovery, "invalid workspace declaration")
		}
		users[name] = kind
		if len(users) > 256 {
			return fail(BudgetExceeded, "workspace object quota exceeded")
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
		delete(users, name)
	}
	if err := metadata.Err(); err != nil {
		return err
	}
	if len(users) != 0 {
		return fail(Recovery, "missing investigation evidence")
	}
	return nil
}
