package shell

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

func validIntentText(v any) (string, bool) {
	x, ok := v.(string)
	return x, ok && x != "" && len(x) <= 512 && utf8.ValidString(x) && strings.IndexByte(x, 0) < 0
}

func validPreviewFlag(v any) (bool, bool) {
	n, ok := v.(int64)
	return n == 1, ok && (n == 0 || n == 1)
}

type previewAuthority interface {
	CanPreview() bool
	CanApply() bool
}

type previewRecovery interface {
	RecoverPending(context.Context) error
}

func lookupSourceDigests(ctx context.Context, lease *Lease, snapshotID, table string, ids []string) (map[string]string, error) {
	if len(ids) == 0 || lease == nil || lease.Source == nil {
		return nil, fail(Admission, "missing source lease")
	}
	var tables []string
	var targetTable string
	var idCol, pathCol int
	switch table {
	case "rename_requests":
		tables = []string{"files", "definitions", "calls", "refs"}
		targetTable, idCol, pathCol = "definitions", 0, 4
	case "retarget_requests":
		tables = []string{"files", "calls"}
		targetTable, idCol, pathCol = "calls", 5, 2
	default:
		return nil, fail(Admission, "unknown request")
	}
	snap, err := lease.Source.Load(ctx, tables)
	if err != nil {
		return nil, err
	}
	if snap.ID == "" || snap.ID != snapshotID {
		return nil, fail(Stale, "stale source snapshot")
	}
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	fileDigests := map[string]string{}
	for _, row := range snap.Tables["files"] {
		if len(row) >= 3 {
			if p, ok := row[0].(string); ok && p != "" {
				if d, ok := row[2].(string); ok && d != "" {
					fileDigests[p] = d
				}
			}
		}
	}
	digests := map[string]string{}
	matched := map[string]bool{}
	var noDigest []string
	for _, row := range snap.Tables[targetTable] {
		if len(row) <= idCol || len(row) <= pathCol {
			continue
		}
		id, _ := row[idCol].(string)
		if !wanted[id] {
			continue
		}
		matched[id] = true
		if p, _ := row[pathCol].(string); p != "" {
			if d := fileDigests[p]; d != "" {
				digests[p] = d
				continue
			}
		}
		noDigest = append(noDigest, id)
	}
	if len(matched) == 0 {
		missing := slices.Clone(ids)
		slices.Sort(missing)
		return nil, &IntentOutcomeError{State: "refused", Reason: "no_target_matched", UnmatchedTargets: missing}
	}
	if len(matched) != len(wanted) {
		var missing []string
		for id := range wanted {
			if !matched[id] {
				missing = append(missing, id)
			}
		}
		slices.Sort(missing)
		return nil, &IntentOutcomeError{State: "refused", Reason: "unmatched_targets", UnmatchedTargets: missing}
	}
	if len(noDigest) > 0 {
		return nil, &IntentOutcomeError{State: "refused", Reason: "incomplete_inventory"}
	}
	if table == "rename_requests" {
		for _, row := range snap.Tables["calls"] {
			if len(row) > 7 {
				if calleeID, _ := row[7].(string); wanted[calleeID] {
					if p, _ := row[2].(string); p != "" {
						if d := fileDigests[p]; d != "" {
							digests[p] = d
						}
					}
				}
			}
		}
		for _, row := range snap.Tables["refs"] {
			if len(row) > 4 {
				if targetID, _ := row[2].(string); wanted[targetID] {
					if p, _ := row[4].(string); p != "" {
						if d := fileDigests[p]; d != "" {
							digests[p] = d
						}
					}
				}
			}
		}
	}
	return digests, nil
}

// Requests are a statement-local collection point. Only the typed outbox is
// durable. A savepoint rolls both objects back through SQLite itself.
func (s *session) stageIntent(ctx context.Context, table string, deps proof) error {
	if s.store.in.Previews == nil {
		return fail(Admission, "preview service unavailable")
	}
	auth, hasAuth := s.store.in.Previews.(previewAuthority)
	base := relation.Intent{
		Origin:           s.store.in.Origin,
		RootID:           s.store.leases["main"].RootID,
		OperationID:      s.store.in.OperationID,
		SourceGeneration: s.store.generations["main"],
	}
	if table == "apply_requests" {
		if hasAuth && !auth.CanApply() {
			return fail(Admission, "edit application not authorized")
		}
		intents, err := collectApplyIntents(ctx, s.store.c, base)
		if err != nil {
			return err
		}
		return s.enqueueOutbox(ctx, "apply_requests", intents, deps)
	}
	if hasAuth && !auth.CanPreview() {
		return fail(Admission, "edit requests not authorized")
	}
	for _, src := range deps {
		if src.Root != base.RootID || src.Reason != "" {
			return fail(IncompleteSelection, "request requires a complete single-root selection")
		}
		if src.Relation == "snapshot" {
			if base.SnapshotID != "" && base.SnapshotID != src.Snapshot {
				return fail(IncompleteSelection, "mixed request generations")
			}
			base.SnapshotID = src.Snapshot
		}
	}
	if base.SnapshotID == "" {
		return fail(IncompleteSelection, "missing authorized snapshot")
	}
	for _, src := range deps {
		if src.Snapshot != "" && src.Snapshot != base.SnapshotID {
			return fail(IncompleteSelection, "historical request dependency")
		}
	}
	intents, err := collectEditIntents(ctx, s.store.c, s.store.leases["main"], table, len(s.store.policy.Objects[table].Columns), base)
	if err != nil {
		return err
	}
	if hasAuth && !auth.CanApply() {
		for _, intent := range intents {
			if !intent.PreviewOnly {
				return fail(Admission, "edit application not authorized")
			}
		}
	}
	return s.enqueueOutbox(ctx, table, intents, deps)
}

func collectApplyIntents(ctx context.Context, c *sql.Conn, base relation.Intent) ([]relation.Intent, error) {
	rows, err := c.QueryContext(ctx, "SELECT plan_id, digest FROM main.apply_requests ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	// A plan with several targets has a row for each, so selecting ready plans
	// can name one plan more than once.
	seen := map[string]string{}
	var intents []relation.Intent
	for rows.Next() {
		var rawPlan, rawDigest any
		if err := rows.Scan(&rawPlan, &rawDigest); err != nil {
			return nil, err
		}
		planID, ok1 := validIntentText(rawPlan)
		digest, ok2 := validIntentText(rawDigest)
		if !ok1 || !ok2 {
			return nil, fail(Admission, "invalid apply request field")
		}
		if prior, ok := seen[planID]; ok {
			if prior != digest {
				return nil, fail(Admission, "conflicting apply requests")
			}
			continue
		}
		seen[planID] = digest
		item := base
		item.Apply = &relation.Apply{PlanID: planID, Digest: digest}
		intents = append(intents, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(intents) == 0 {
		return nil, unmatched("no_plan_matched")
	}
	return intents, nil
}

func collectEditIntents(ctx context.Context, c *sql.Conn, lease *Lease, table string, n int, base relation.Intent) ([]relation.Intent, error) {
	// #nosec G202 -- quote escapes table names and any values use placeholders.
	rows, err := c.QueryContext(ctx, "SELECT * FROM main."+quote(table)+" ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if n != 4 && n != 5 {
		return nil, fail(Admission, "unexpected request schema")
	}
	switch table {
	case "rename_requests":
		return collectRenameIntents(ctx, rows, lease, base, n)
	case "retarget_requests":
		return collectRetargetIntents(ctx, rows, lease, base, n)
	default:
		return nil, fail(Admission, "unknown request")
	}
}

func collectRenameIntents(ctx context.Context, rows *sql.Rows, lease *Lease, base relation.Intent, n int) ([]relation.Intent, error) {
	seen := map[string]bool{}
	var renames []relation.Rename
	var previewFlag, hasPreview bool
	for rows.Next() {
		var values [5]any
		args := make([]any, n)
		for i := 0; i < n; i++ {
			args[i] = &values[i]
		}
		if err := rows.Scan(args...); err != nil {
			return nil, err
		}
		snap, ok0 := validIntentText(values[0])
		defID, ok1 := validIntentText(values[1])
		newName, ok2 := validIntentText(values[2])
		preview, ok3 := validPreviewFlag(values[3])
		if !ok0 || !ok1 || !ok2 || !ok3 {
			return nil, fail(Admission, "invalid request field")
		}
		if snap != base.SnapshotID {
			return nil, fail(Admission, "stale request snapshot")
		}
		if seen[defID] || len(seen) >= 256 {
			return nil, fail(Admission, "duplicate or excessive rename selection")
		}
		if hasPreview && previewFlag != preview {
			return nil, fail(Admission, "mixed preview flags")
		}
		previewFlag, hasPreview = preview, true
		seen[defID] = true
		renames = append(renames, relation.Rename{DefinitionID: defID, NewName: newName})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(renames) == 0 {
		return nil, unmatched("no_target_matched")
	}
	// Renames of one statement often meet in one file, so they are one plan.
	item := base
	item.PreviewOnly = previewFlag
	item.Rename = renames
	digests, err := lookupSourceDigests(ctx, lease, base.SnapshotID, "rename_requests", item.Targets())
	if err != nil {
		return nil, err
	}
	item.SourceDigests = digests
	return []relation.Intent{item}, nil
}

func collectRetargetIntents(ctx context.Context, rows *sql.Rows, lease *Lease, base relation.Intent, n int) ([]relation.Intent, error) {
	sites := map[string]bool{}
	var siteIDs []string
	var retargets []relation.Retarget
	var previewFlag bool
	hasPreview := false
	for rows.Next() {
		var values [5]any
		args := make([]any, n)
		for i := 0; i < n; i++ {
			args[i] = &values[i]
		}
		if err := rows.Scan(args...); err != nil {
			return nil, err
		}
		snap, ok0 := validIntentText(values[0])
		siteID, ok1 := validIntentText(values[1])
		calleeID, ok2 := validIntentText(values[2])
		replaceID, ok3 := validIntentText(values[3])
		preview, ok4 := validPreviewFlag(values[4])
		if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 {
			return nil, fail(Admission, "invalid request field")
		}
		if snap != base.SnapshotID {
			return nil, fail(Admission, "stale request snapshot")
		}
		if hasPreview && previewFlag != preview {
			return nil, fail(Admission, "mixed preview flags")
		}
		previewFlag, hasPreview = preview, true
		if sites[siteID] || len(sites) >= 256 {
			return nil, fail(Admission, "duplicate or excessive retarget selection")
		}
		sites[siteID] = true
		siteIDs = append(siteIDs, siteID)
		retargets = append(retargets, relation.Retarget{SiteID: siteID, ExpectedCalleeID: calleeID, ReplacementID: replaceID})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(retargets) == 0 {
		return nil, unmatched("no_target_matched")
	}
	item := base
	item.PreviewOnly = previewFlag
	item.Retarget = retargets
	digests, err := lookupSourceDigests(ctx, lease, base.SnapshotID, "retarget_requests", siteIDs)
	if err != nil {
		return nil, err
	}
	item.SourceDigests = digests
	return []relation.Intent{item}, nil
}

func (s *session) enqueueOutbox(ctx context.Context, table string, intents []relation.Intent, deps proof) error {
	// #nosec G202 -- quote escapes table names and any values use placeholders.
	if _, err := s.store.c.ExecContext(ctx, "DELETE FROM main."+quote(table)); err != nil {
		return err
	}
	for _, intent := range intents {
		id, payload, err := intent.Outbox()
		if err != nil {
			return err
		}
		if _, err = s.store.c.ExecContext(ctx, "INSERT OR IGNORE INTO main.howl_outbox VALUES(?,?)", id, string(payload)); err != nil {
			return err
		}
	}
	held, err := s.store.loadOutbox(ctx)
	if err != nil {
		return err
	}
	// The writer is held, so what waits now is what waits at the commit.
	if err := s.store.in.Previews.Admit(ctx, held.previews); err != nil {
		return err
	}
	s.store.tx.mark(deps)
	return nil
}

// outbox is what a database's committed requests still wait for. A row whose
// content does not match its identity asks for nothing that can be carried out.
type outbox struct {
	previews []relation.Intent
	invalid  []string
}

func (s *workspaceStore) loadOutbox(ctx context.Context) (held outbox, err error) {
	rows, err := s.c.QueryContext(ctx, "SELECT id,payload FROM main.howl_outbox ORDER BY rowid")
	if err != nil {
		return held, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	root := s.leases["main"].RootID
	for rows.Next() {
		var id, payload string
		if err := rows.Scan(&id, &payload); err != nil {
			return held, err
		}
		if intent, ok := decodePreviewOutbox(id, payload, root); ok {
			held.previews = append(held.previews, intent)
			continue
		}
		held.invalid = append(held.invalid, id)
	}
	return held, rows.Err()
}

func decodePreviewOutbox(id, payload, root string) (relation.Intent, bool) {
	var intent relation.Intent
	if err := json.Unmarshal([]byte(payload), &intent); err != nil || intent.RootID != root {
		return intent, false
	}
	expected, canonical, err := intent.Outbox()
	intent.PlanID = id
	return intent, err == nil && expected == id && bytes.Equal(canonical, []byte(payload))
}

// deliverIntents hands committed requests to the host, after a commit and on a
// writable open. A crash before the row is removed is safe, because the host
// deduplicates by PlanID. A request that cannot be settled
// yet stays for the next time. Only the operation that made it is told.
func (s *workspaceStore) deliverIntents(ctx context.Context) error {
	if s.policy.ReadOnly || s.in.Previews == nil {
		return nil
	}
	held, err := s.loadOutbox(ctx)
	if err != nil {
		return err
	}
	var done []string
	var own []error
	if len(held.previews) != 0 {
		current := s.leases["main"].Validate(ctx)
		var waiting map[string]error
		if current == nil {
			waiting = s.in.Previews.Enqueue(ctx, held.previews)
		}
		for _, intent := range held.previews {
			err := cmp.Or(current, waiting[intent.PlanID])
			if err == nil || IsDurableOutcome(err) {
				done = append(done, intent.PlanID)
			}
			if err != nil && intent.OperationID == s.in.OperationID {
				own = append(own, err)
			}
		}
	}
	_, err = s.clearOutbox(ctx, done)
	removed, damaged := s.clearOutbox(ctx, held.invalid)
	if removed {
		s.damaged += len(held.invalid)
	}
	if rec, ok := s.in.Previews.(previewRecovery); ok {
		if recErr := rec.RecoverPending(ctx); recErr != nil {
			own = append(own, recErr)
		}
	}
	return errors.Join(errors.Join(own...), err, damaged)
}

// clearOutbox removes what the host took over. A row left behind is offered
// again and recognized, so a database in use is not a failure here.
func (s *workspaceStore) clearOutbox(ctx context.Context, ids []string) (removed bool, err error) {
	if len(ids) == 0 {
		return false, nil
	}
	if err := s.acquireWriter(ctx); Kind(err) == Busy {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer s.releaseWriter()
	list, err := json.Marshal(ids)
	if err != nil {
		return false, err
	}
	err = s.in.Broker.Guard(ctx, []string{s.leases["main"].RootID}, func() error {
		_, err := s.c.ExecContext(ctx, "DELETE FROM main.howl_outbox WHERE id IN (SELECT value FROM json_each(?))", string(list))
		return err
	})
	if Kind(err) == Busy {
		return false, nil
	}
	return err == nil, err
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
