package shell

import (
	"bytes"
	"cmp"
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

func decodeHostRequestOutbox(id, raw, wantRoot string) (string, []HostRequest, error) {
	var env hostRequestOutboxEnvelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil || env.RootID != wantRoot || env.OperationID == "" || env.Ordinal <= 0 || len(env.Requests) == 0 {
		return "", nil, errors.New("invalid pending host request")
	}
	reqs := make([]HostRequest, 0, len(env.Requests))
	for i, item := range env.Requests {
		payload := make(map[string]any, len(item.Payload))
		for k, sv := range item.Payload {
			v, err := decodeOutboxScalar(sv)
			if err != nil {
				return "", nil, err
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
		return "", nil, errors.New("invalid pending host request identity")
	}
	return env.OperationID, reqs, nil
}

type heldRequests struct {
	id, operation string
	requests      []HostRequest
}

// outbox is what a database's committed requests still wait for. A row whose
// content does not match its identity asks for nothing that can be carried out.
type outbox struct {
	previews []relation.Intent
	hosts    []heldRequests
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
		if strings.HasPrefix(id, hostRequestOutboxPrefix) {
			if operation, requests, err := decodeHostRequestOutbox(id, payload, root); err == nil {
				held.hosts = append(held.hosts, heldRequests{id, operation, requests})
				continue
			}
		} else if intent, ok := decodePreviewOutbox(id, payload, root); ok {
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
// deduplicates by PlanID or HostRequest.ID. A request that cannot be settled
// yet stays for the next time. Only the operation that made it is told.
func (s *workspaceStore) deliverIntents(ctx context.Context) error {
	if s.policy.ReadOnly {
		return nil
	}
	held, err := s.loadOutbox(ctx)
	if err != nil {
		return err
	}
	done := held.invalid
	var own []error
	settle := func(id, operation string, err error) {
		if err == nil {
			done = append(done, id)
		} else if operation == s.in.OperationID {
			own = append(own, err)
		}
	}
	if s.in.Previews != nil && len(held.previews) != 0 {
		current := s.leases["main"].Validate(ctx)
		var waiting map[string]error
		if current == nil {
			waiting = s.in.Previews.Enqueue(ctx, held.previews)
		}
		for _, intent := range held.previews {
			settle(intent.PlanID, intent.OperationID, cmp.Or(current, waiting[intent.PlanID]))
		}
	}
	for _, request := range held.hosts {
		settle(request.id, request.operation, s.applyHostRequests(ctx, request.requests))
	}
	return errors.Join(errors.Join(own...), s.clearOutbox(ctx, done))
}

func (s *workspaceStore) applyHostRequests(ctx context.Context, requests []HostRequest) error {
	if s.in.ApplyRequests == nil {
		return fail(Admission, "host request owner unavailable")
	}
	if err := s.leases["main"].Validate(ctx); err != nil {
		return err
	}
	return s.in.ApplyRequests(ctx, cloneHostRequests(requests))
}

// clearOutbox removes what the host took over. A row left behind is offered
// again and recognized, so a database in use is not a failure here.
func (s *workspaceStore) clearOutbox(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := s.acquireWriter(ctx); Kind(err) == Busy {
		return nil
	} else if err != nil {
		return err
	}
	defer s.releaseWriter()
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	err = s.in.Broker.Guard(ctx, []string{s.leases["main"].RootID}, func() error {
		_, err := s.c.ExecContext(ctx, "DELETE FROM main.howl_outbox WHERE id IN (SELECT value FROM json_each(?))", string(list))
		return err
	})
	if Kind(err) == Busy {
		return nil
	}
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
