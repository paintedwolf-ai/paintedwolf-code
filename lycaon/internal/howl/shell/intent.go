package shell

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Requests are a statement-local collection point. Only the typed outbox is
// durable. A savepoint rolls both objects back through SQLite itself.
func (s *session) stageIntent(ctx context.Context, table string, deps proof) error {
	if s.store.in.Previews == nil {
		return errors.New("preview service unavailable")
	}
	intent := relation.Intent{Origin: s.store.in.Origin, RootID: s.store.leases["main"].RootID, OperationID: s.store.in.OperationID, Ordinal: len(s.result.Commits) + 1, Statement: s.statements}
	for _, src := range deps {
		if src.Root != intent.RootID || src.Reason != "" {
			return fail(IncompleteSelection, "request requires a complete single-root selection")
		}
		if src.Relation == "snapshot" {
			if intent.SnapshotID != "" && intent.SnapshotID != src.Snapshot {
				return fail(IncompleteSelection, "mixed request generations")
			}
			intent.SnapshotID = src.Snapshot
		}
	}
	if intent.SnapshotID == "" {
		return fail(IncompleteSelection, "missing authorized snapshot")
	}
	for _, src := range deps {
		if src.Snapshot != "" && src.Snapshot != intent.SnapshotID {
			return fail(IncompleteSelection, "historical request dependency")
		}
	}
	// #nosec G202 -- quote escapes table names and any values use placeholders.
	rows, err := s.store.c.QueryContext(ctx, "SELECT * FROM main."+quote(table)+" ORDER BY rowid")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	sites := map[string]bool{}
	for rows.Next() {
		var values [4]any
		columns := s.store.policy.Objects[table].Columns
		n := len(columns)
		if n != 3 && n != 4 {
			return errors.New("unexpected request schema")
		}
		var args []any
		for i := 0; i < n; i++ {
			args = append(args, &values[i])
		}
		if err := rows.Scan(args...); err != nil {
			return err
		}
		text := make(map[string]string, n)
		for i, v := range values[:n] {
			x, ok := v.(string)
			if !ok || x == "" || len(x) > 512 || !utf8.ValidString(x) || strings.IndexByte(x, 0) >= 0 {
				return errors.New("invalid request field")
			}
			text[columns[i].Name] = x
		}
		if text["snapshot_id"] != intent.SnapshotID {
			return fail(IncompleteSelection, "stale request snapshot")
		}
		switch table {
		case "rename_requests":
			if intent.Rename != nil {
				return fail(IncompleteSelection, "ambiguous rename")
			}
			intent.Rename = &relation.Rename{DefinitionID: text["definition_id"], NewName: text["new_name"]}
		case "retarget_requests":
			site := text["site_id"]
			if sites[site] || len(sites) >= 256 {
				return fail(IncompleteSelection, "duplicate or excessive retarget selection")
			}
			sites[site] = true
			intent.Retarget = append(intent.Retarget, relation.Retarget{SiteID: site, ExpectedCalleeID: text["expected_callee_id"], ReplacementID: text["replacement_id"]})
		default:
			return errors.New("unknown request")
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if intent.Rename == nil && len(intent.Retarget) == 0 {
		fmt.Fprintln(s.store.in.Stderr, "sqlite3: edit_selection=empty preview_queued=false")
		return nil
	}
	// #nosec G202 -- quote escapes table names and any values use placeholders.
	if _, err := s.store.c.ExecContext(ctx, "DELETE FROM main."+quote(table)); err != nil {
		return err
	}
	id, payload, err := intent.Outbox()
	if err != nil {
		return err
	}
	if _, err = s.store.c.ExecContext(ctx, "INSERT INTO main.howl_outbox VALUES(?,?)", id, string(payload)); err != nil {
		return err
	}
	s.store.tx.mark(deps)
	return nil
}

// Drain only after a durable commit or on a writable reopen. A crash between
// enqueue and deletion is safe because the host deduplicates by PlanID.
func (s *workspaceStore) deliverIntents(ctx context.Context) error {
	if s.policy.ReadOnly || s.in.Previews == nil {
		return nil
	}
	for {
		var id, payload string
		err := s.c.QueryRowContext(ctx, "SELECT id,payload FROM main.howl_outbox ORDER BY rowid LIMIT 1").Scan(&id, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var intent relation.Intent
		if err := json.Unmarshal([]byte(payload), &intent); err != nil || intent.RootID != s.leases["main"].RootID {
			return errors.New("invalid pending preview")
		}
		expected, canonical, err := intent.Outbox()
		if err != nil {
			return err
		}
		if expected != id || !bytes.Equal(canonical, []byte(payload)) {
			return errors.New("invalid pending preview identity")
		}
		intent.PlanID = id
		if err := s.leases["main"].Validate(ctx); err != nil {
			return err
		}
		if err := s.in.Previews.Enqueue(ctx, intent); err != nil {
			return err
		}
		if err := s.acquireWriter(ctx); err != nil {
			return err
		}
		err = s.in.Broker.Guard(ctx, []string{intent.RootID}, func() error {
			_, err := s.c.ExecContext(ctx, "DELETE FROM main.howl_outbox WHERE id=?", id)
			return err
		})
		s.releaseWriter()
		if err != nil {
			return err
		}
	}
}

func (s *workspaceStore) refreshEdits(ctx context.Context, capabilities, plans bool) error {
	if capabilities {
		planner, ok := s.leases["main"].Source.(relation.Planner)
		if !ok {
			return errors.New("edit capabilities unavailable")
		}
		rows, err := planner.EditCapabilities(ctx)
		if err != nil {
			return err
		}
		if err := s.fillCatalog(ctx, "edit_capabilities", rows); err != nil {
			return err
		}
	}
	if plans {
		if s.in.Previews == nil {
			return errors.New("preview service unavailable")
		}
		catalog, err := s.in.Previews.Catalog(ctx, s.leases["main"].RootID)
		if err != nil {
			return err
		}
		for _, name := range []string{"edit_plans", "edit_hunks"} {
			rows, ok := catalog[name]
			if !ok {
				return errors.New("missing preview catalog")
			}
			if err := s.fillCatalog(ctx, name, rows); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s *workspaceStore) fillCatalog(ctx context.Context, name string, rows [][]any) error {
	o := s.policy.Objects[schema.CatalogSchema+"."+name]
	if err := o.Validate(ctx, rows); err != nil {
		return err
	}
	// #nosec G202 -- quote escapes table names and any values use placeholders.
	if _, err := s.c.ExecContext(ctx, "DELETE FROM "+schema.CatalogSchema+"."+quote(name)); err != nil {
		return err
	}
	// #nosec G202 -- quote escapes table names and any values use placeholders.
	text := "INSERT INTO " + schema.CatalogSchema + "." + quote(name) + " VALUES(" + strings.TrimSuffix(strings.Repeat("?,", len(o.Columns)), ",") + ")"
	for _, row := range rows {
		if _, err := s.c.ExecContext(ctx, text, row...); err != nil {
			return err
		}
	}
	return nil
}
