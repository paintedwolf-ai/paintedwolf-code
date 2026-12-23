package shell

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	for _, row := range snap.Tables[targetTable] {
		if len(row) <= idCol || len(row) <= pathCol {
			continue
		}
		id, _ := row[idCol].(string)
		if !wanted[id] {
			continue
		}
		if p, _ := row[pathCol].(string); p != "" {
			if d := fileDigests[p]; d != "" {
				digests[p] = d
				matched[id] = true
			}
		}
	}
	if len(matched) != len(wanted) {
		return nil, fail(Admission, "incomplete source evidence")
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
			return fail(Admission, "request requires a complete single-root selection")
		}
		if src.Relation == "snapshot" {
			if base.SnapshotID != "" && base.SnapshotID != src.Snapshot {
				return fail(Admission, "mixed request generations")
			}
			base.SnapshotID = src.Snapshot
		}
	}
	if base.SnapshotID == "" {
		return fail(Admission, "missing authorized snapshot")
	}
	for _, src := range deps {
		if src.Snapshot != "" && src.Snapshot != base.SnapshotID {
			return fail(Admission, "historical request dependency")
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
		return nil, fail(Admission, "no_target_matched")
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
	var intents []relation.Intent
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
		seen[defID] = true
		item := base
		item.PreviewOnly = preview
		item.Rename = &relation.Rename{DefinitionID: defID, NewName: newName}
		intents = append(intents, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(intents) == 0 {
		return nil, fail(Admission, "no_target_matched")
	}
	for i := range intents {
		digests, err := lookupSourceDigests(ctx, lease, base.SnapshotID, "rename_requests", []string{intents[i].Rename.DefinitionID})
		if err != nil {
			return nil, err
		}
		intents[i].SourceDigests = digests
	}
	return intents, nil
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
		return nil, fail(Admission, "no_target_matched")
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
	s.store.tx.mark(deps)
	return nil
}

const hostRequestOutboxPrefix = "hostreq:"

type outboxScalarValue struct {
	Kind  string  `json:"k"`
	Text  string  `json:"s,omitempty"`
	Int   int64   `json:"i,omitempty"`
	Float float64 `json:"f,omitempty"`
	Bool  bool    `json:"b,omitempty"`
	Bytes *[]byte `json:"y,omitempty"`
}

type hostRequestOutboxItem struct {
	Table   string                       `json:"table"`
	Columns []string                     `json:"columns"`
	Payload map[string]outboxScalarValue `json:"payload"`
}

type hostRequestOutboxEnvelope struct {
	RootID      string                  `json:"root_id"`
	OperationID string                  `json:"operation_id"`
	Ordinal     int                     `json:"ordinal"`
	Requests    []hostRequestOutboxItem `json:"requests"`
}

func encodeOutboxScalar(v any) (outboxScalarValue, error) {
	switch x := v.(type) {
	case nil:
		return outboxScalarValue{Kind: "null"}, nil
	case string:
		if !utf8.ValidString(x) {
			return outboxScalarValue{}, errors.New("invalid utf-8 host request scalar")
		}
		return outboxScalarValue{Kind: "text", Text: x}, nil
	case bool:
		return outboxScalarValue{Kind: "bool", Bool: x}, nil
	case int64:
		return outboxScalarValue{Kind: "int", Int: x}, nil
	case float64:
		return outboxScalarValue{Kind: "float", Float: x}, nil
	case []byte:
		if x == nil {
			return outboxScalarValue{Kind: "null"}, nil
		}
		cp := make([]byte, len(x))
		copy(cp, x)
		return outboxScalarValue{Kind: "blob", Bytes: &cp}, nil
	default:
		return outboxScalarValue{}, errors.New("unsupported host request scalar")
	}
}

func decodeOutboxScalar(v outboxScalarValue) (any, error) {
	switch v.Kind {
	case "null":
		return nil, nil
	case "text":
		if !utf8.ValidString(v.Text) {
			return nil, errors.New("invalid utf-8 host request outbox scalar")
		}
		return v.Text, nil
	case "bool":
		return v.Bool, nil
	case "int":
		return v.Int, nil
	case "float":
		return v.Float, nil
	case "blob":
		if v.Bytes == nil {
			return nil, errors.New("missing blob bytes in host request outbox")
		}
		cp := make([]byte, len(*v.Bytes))
		copy(cp, *v.Bytes)
		return cp, nil
	default:
		return nil, errors.New("invalid host request outbox scalar")
	}
}

func encodeHostRequestOutbox(rootID, opID string, ordinal int, reqs []HostRequest) (string, []byte, error) {
	items := make([]hostRequestOutboxItem, 0, len(reqs))
	for _, r := range reqs {
		frozen, ok := freezeHostRequest(r)
		if !ok {
			return "", nil, errors.New("invalid host request for outbox")
		}
		encPayload := make(map[string]outboxScalarValue, len(frozen.Payload))
		for k, v := range frozen.Payload {
			sv, err := encodeOutboxScalar(v)
			if err != nil {
				return "", nil, err
			}
			encPayload[k] = sv
		}
		items = append(items, hostRequestOutboxItem{
			Table:   frozen.Table,
			Columns: frozen.Columns,
			Payload: encPayload,
		})
	}
	env := hostRequestOutboxEnvelope{
		RootID:      rootID,
		OperationID: opID,
		Ordinal:     ordinal,
		Requests:    items,
	}
	payload, err := json.Marshal(env)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(payload)
	return hostRequestOutboxPrefix + hex.EncodeToString(sum[:]), payload, nil
}

func decodeHostRequestOutbox(id, raw, wantRoot string) ([]HostRequest, error) {
	var env hostRequestOutboxEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil || env.RootID != wantRoot || env.OperationID == "" || env.Ordinal <= 0 || len(env.Requests) == 0 {
		return nil, errors.New("invalid pending host request")
	}
	reqs := make([]HostRequest, 0, len(env.Requests))
	for i, item := range env.Requests {
		payload := make(map[string]any, len(item.Payload))
		for k, sv := range item.Payload {
			v, err := decodeOutboxScalar(sv)
			if err != nil {
				return nil, err
			}
			payload[k] = v
		}
		reqs = append(reqs, HostRequest{
			ID:      fmt.Sprintf("%s#%d", id, i),
			Table:   item.Table,
			Columns: item.Columns,
			Payload: payload,
		})
	}
	expectedID, canonical, err := encodeHostRequestOutbox(env.RootID, env.OperationID, env.Ordinal, reqs)
	if err != nil || expectedID != id || !bytes.Equal(canonical, []byte(raw)) {
		return nil, errors.New("invalid pending host request identity")
	}
	return reqs, nil
}

type outboxRow struct{ id, payload string }

func (s *workspaceStore) loadPendingOutboxRows(ctx context.Context) (pending []outboxRow, err error) {
	rows, err := s.c.QueryContext(ctx, "SELECT id,payload FROM main.howl_outbox WHERE id NOT LIKE 'overlay:%' ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	for rows.Next() {
		var r outboxRow
		if scanErr := rows.Scan(&r.id, &r.payload); scanErr != nil {
			return nil, scanErr
		}
		pending = append(pending, r)
	}
	return pending, rows.Err()
}

// Drain only after a durable commit or on a writable reopen. A crash between
// enqueue/apply and deletion is safe because the host deduplicates by PlanID
// or HostRequest.ID.
func (s *workspaceStore) deliverIntents(ctx context.Context) error {
	if s.policy.ReadOnly {
		return nil
	}
	pending, err := s.loadPendingOutboxRows(ctx)
	if err != nil {
		return err
	}
	var outcomes []error
	for _, r := range pending {
		deliver := s.deliverPreviewOutbox
		if strings.HasPrefix(r.id, hostRequestOutboxPrefix) {
			deliver = s.deliverHostRequestOutbox
		} else if s.in.Previews == nil {
			continue
		}
		if err := deliver(ctx, r.id, r.payload); err != nil {
			outcomes = append(outcomes, err)
			if !IsDurableOutcome(err) {
				return errors.Join(outcomes...)
			}
		}
	}
	if rec, ok := s.in.Previews.(previewRecovery); ok {
		outcomes = append(outcomes, rec.RecoverPending(ctx))
	}
	return errors.Join(outcomes...)
}

func (s *workspaceStore) deliverHostRequestOutbox(ctx context.Context, id, payload string) error {
	if s.in.ApplyRequests == nil {
		return fail(Admission, "host request owner unavailable")
	}
	rootID := s.leases["main"].RootID
	reqs, err := decodeHostRequestOutbox(id, payload, rootID)
	if err != nil {
		return err
	}
	if err := s.leases["main"].Validate(ctx); err != nil {
		return err
	}
	if err := s.in.ApplyRequests(ctx, cloneHostRequests(reqs)); err != nil {
		return err
	}
	return s.deleteOutboxRow(ctx, rootID, id)
}

func (s *workspaceStore) deliverPreviewOutbox(ctx context.Context, id, payload string) error {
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
	outcome := s.in.Previews.Enqueue(ctx, intent)
	if outcome != nil && !IsDurableOutcome(outcome) {
		return outcome
	}
	if err := s.deleteOutboxRow(ctx, intent.RootID, id); err != nil {
		return errors.Join(outcome, err)
	}
	return outcome
}

func (s *workspaceStore) deleteOutboxRow(ctx context.Context, rootID, id string) error {
	if err := s.acquireWriter(ctx); err != nil {
		return err
	}
	err := s.in.Broker.Guard(ctx, []string{rootID}, func() error {
		_, err := s.c.ExecContext(ctx, "DELETE FROM main.howl_outbox WHERE id=?", id)
		return err
	})
	s.releaseWriter()
	return err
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
