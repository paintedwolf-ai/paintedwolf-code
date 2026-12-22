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
			return errors.New("request requires a complete single-root selection")
		}
		if src.Relation == "snapshot" {
			if intent.SnapshotID != "" && intent.SnapshotID != src.Snapshot {
				return errors.New("mixed request generations")
			}
			intent.SnapshotID = src.Snapshot
		}
	}
	if intent.SnapshotID == "" {
		return errors.New("missing authorized snapshot")
	}
	for _, src := range deps {
		if src.Snapshot != "" && src.Snapshot != intent.SnapshotID {
			return errors.New("historical request dependency")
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
		n := len(s.store.policy.Objects[table].Columns)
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
		var text [4]string
		for i, v := range values[:n] {
			x, ok := v.(string)
			if !ok || x == "" || len(x) > 512 || !utf8.ValidString(x) || strings.IndexByte(x, 0) >= 0 {
				return errors.New("invalid request field")
			}
			text[i] = x
		}
		if text[0] != intent.SnapshotID {
			return errors.New("stale request snapshot")
		}
		switch table {
		case "rename_requests":
			if intent.Rename != nil {
				return errors.New("ambiguous rename")
			}
			intent.Rename = &relation.Rename{DefinitionID: text[1], NewName: text[2]}
		case "retarget_requests":
			if sites[text[1]] || len(sites) >= 256 {
				return errors.New("duplicate or excessive retarget selection")
			}
			sites[text[1]] = true
			intent.Retarget = append(intent.Retarget, relation.Retarget{SiteID: text[1], ExpectedCalleeID: text[2], ReplacementID: text[3]})
		default:
			return errors.New("unknown request")
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if intent.Rename == nil && len(intent.Retarget) == 0 {
		fmt.Fprintln(s.store.in.Stderr, "empty edit selection, no preview queued")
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
	rows, err := s.c.QueryContext(ctx, "SELECT id,payload FROM main.howl_outbox ORDER BY rowid")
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
	for _, r := range pending {
		if strings.HasPrefix(r.id, recordCommitWitnessPrefix) {
			if err := s.deliverRecordCommitWitnessOutbox(ctx, r.id, r.payload); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(r.id, hostRequestOutboxPrefix) {
			if err := s.deliverHostRequestOutbox(ctx, r.id, r.payload); err != nil {
				return err
			}
			continue
		}
		if s.in.Previews == nil {
			continue
		}
		if err := s.deliverPreviewOutbox(ctx, r.id, r.payload); err != nil {
			return err
		}
	}
	return nil
}

func (s *workspaceStore) deliverRecordCommitWitnessOutbox(ctx context.Context, id, payload string) error {
	if s.in.RequestSettler == nil {
		return nil
	}
	witness, err := decodeRecordCommitWitness(id, payload)
	if err != nil {
		return err
	}
	if err := s.validateCommitWitnessScope(witness); err != nil {
		return err
	}
	if err := s.leases["main"].Validate(ctx); err != nil {
		return err
	}
	prior, ok, err := s.in.RequestSettler.LookupDecision(ctx, witness.Receipt)
	if err != nil {
		return err
	}
	if ok {
		if matchErr := validateReceiptMatch(witness.Receipt, prior.Receipt); matchErr != nil {
			return matchErr
		}
	}
	if !ok || !prior.CommitDone || !prior.DeferredDone {
		if _, commitErr := s.in.RequestSettler.CommitReservation(ctx, witness.Receipt); commitErr != nil {
			if !errors.Is(commitErr, ErrReservationNotFound) {
				return commitErr
			}
			restorer, canRestore := s.in.RequestSettler.(WitnessRestorer)
			if !canRestore {
				return commitErr
			}
			if _, restoreErr := restorer.RestoreCommittedWitness(ctx, witness); restoreErr != nil {
				return errors.Join(commitErr, restoreErr)
			}
		}
		if s.in.Recovery != nil && s.in.Recovery.Store != nil {
			if _, recErr := RecoverReservations(ctx, s.in.Recovery.Store, s.in.RequestSettler, s.in.Recovery.Scope); recErr != nil {
				return recErr
			}
		}
	}
	return s.deleteOutboxRow(ctx, s.leases["main"].RootID, id)
}

func (s *workspaceStore) validateCommitWitnessScope(witness Reservation) error {
	r := witness.Receipt
	if r.OperationID == "" || r.Ordinal <= 0 || r.PayloadDigest == "" || (len(witness.Mutations) == 0 && len(witness.Deferred) == 0) {
		return fail(Recovery, "incomplete record commit witness")
	}
	if s.in.SessionID != "" && r.SessionID != s.in.SessionID {
		return classify(Stale, ErrOperationConflict)
	}
	if s.in.Principal != "" && r.Principal != s.in.Principal {
		return classify(Stale, ErrOperationConflict)
	}
	if s.in.Recovery != nil && s.in.Recovery.Scope.SessionID != "" && r.SessionID != s.in.Recovery.Scope.SessionID {
		return classify(Stale, ErrOperationConflict)
	}
	return nil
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
	if err := s.in.Previews.Enqueue(ctx, intent); err != nil {
		return err
	}
	return s.deleteOutboxRow(ctx, intent.RootID, id)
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
	o := s.policy.Objects["howl."+name]
	if err := o.Validate(ctx, rows); err != nil {
		return err
	}
	// #nosec G202 -- quote escapes table names and any values use placeholders.
	if _, err := s.c.ExecContext(ctx, "DELETE FROM howl."+quote(name)); err != nil {
		return err
	}
	// #nosec G202 -- quote escapes table names and any values use placeholders.
	text := "INSERT INTO howl." + quote(name) + " VALUES(" + strings.TrimSuffix(strings.Repeat("?,", len(o.Columns)), ",") + ")"
	for _, row := range rows {
		if _, err := s.c.ExecContext(ctx, text, row...); err != nil {
			return err
		}
	}
	return nil
}
