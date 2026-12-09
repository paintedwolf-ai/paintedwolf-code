package migrations

import (
	"context"
	"crypto/sha1" //nolint:gosec // RFC 9562 version 5 names an identity; it protects nothing.
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"math"
)

const noteCarrierShape = "b27d54b73db3a40219a5c4a23a8c4f1c099ce8a56c285c4c9d1352168009cc76"

var noteCarrierStep = Step{
	ID:       "note-carrier",
	From:     Baseline{Revision: 5, Shape: checkpointFamilyScopesShape},
	To:       Baseline{Revision: 5, Shape: noteCarrierShape},
	Checksum: "a4259fabef34c8f13d4c7ff896eddd3eeaf2b971f9082a9466d4868943d1e7e9",
}

//go:embed note_carrier.sql
var noteCarrierSQL []byte

// NoteCarrier records each agent note's carrier, the assistant message whose
// tool calls it reads above. A note's id was derived from its carrier's id, so
// the backfill recovers every carrier still stored.
func NoteCarrier() Part {
	return Part{Source: noteCarrierSQL, Apply: migrateNoteCarrier, Validate: validateNoteCarrier, Writes: noteCarrierWrites}
}

// WithNoteCarrier extends every registered revision-5 format through checkpoint
// family scopes to record each agent note's carrier.
func (r *Registry) WithNoteCarrier(target Baseline) (*Registry, error) {
	previous := noteCarrierStep.From
	sealed, err := r.WithCheckpointFamilyScopes(previous)
	if err != nil {
		return nil, err
	}
	if target != noteCarrierStep.To || fmt.Sprintf("%x", sha256.Sum256(noteCarrierSQL)) != noteCarrierStep.Checksum {
		return nil, fmt.Errorf("unrecognized note carrier storage format (got %s, want %s)", target.Shape, noteCarrierStep.To.Shape)
	}
	sealed.formatSteps[previous] = composeStep(noteCarrierStep, NoteCarrier())
	sealed.current = target
	return sealed, nil
}

// noteCarrierNames freezes the shipped note-id derivations: the carrier's own
// published text, and the host's progress note.
var noteCarrierNames = []string{"agent-note:", "agent-note-host:"}

var oidNamespace = [16]byte{0x6b, 0xa7, 0xb8, 0x12, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}

func derivedNoteID(name string) string {
	hash := sha1.New() //nolint:gosec // RFC 9562 version 5 names an identity; it protects nothing.
	hash.Write(oidNamespace[:])
	hash.Write([]byte(name))
	id := hash.Sum(nil)[:16]
	id[6], id[8] = id[6]&0x0f|0x50, id[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func migrateNoteCarrier(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, string(noteCarrierSQL)); err != nil {
		return err
	}
	after := ""
	for {
		carriers, err := noteCarrierBatch(ctx, tx, after)
		if err != nil || len(carriers) == 0 {
			return err
		}
		for _, carrier := range carriers {
			after = carrier
			for _, name := range noteCarrierNames {
				if _, err := tx.ExecContext(ctx, `UPDATE messages SET note_carrier_id = ? WHERE id = ? AND kind = 'agent_note'`,
					carrier, derivedNoteID(name+carrier)); err != nil {
					return err
				}
			}
		}
	}
}

// noteCarrierBatch reads the next page of assistant messages with tool calls.
func noteCarrierBatch(ctx context.Context, tx *sql.Tx, after string) (out []string, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM messages
WHERE role = 'assistant' AND kind != 'agent_note' AND tool_calls_json NOT IN ('', '[]', 'null') AND id > ?
ORDER BY id LIMIT 256`, after)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// validateNoteCarrier requires every stamped carrier to name a stored message.
func validateNoteCarrier(ctx context.Context, tx *sql.Tx) error {
	var dangling int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages n
WHERE n.note_carrier_id != '' AND NOT EXISTS (SELECT 1 FROM messages c WHERE c.id = n.note_carrier_id)`).Scan(&dangling); err != nil {
		return err
	}
	if dangling != 0 {
		return fmt.Errorf("%d agent notes name a carrier that is not stored", dangling)
	}
	return nil
}

// Charge each note's rewrite and the ALTER's schema page work.
const noteCarrierFixedBytes = 1 << 20

func noteCarrierWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var notes, text int64
	if err := store.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(length(CAST(content AS BLOB)) + 256), 0)
FROM messages WHERE kind = 'agent_note'`).Scan(&notes, &text); err != nil {
		return 0, err
	}
	if notes < 0 || text < 0 || uint64(text) > (math.MaxUint64-noteCarrierFixedBytes)/2 {
		return 0, fmt.Errorf("note carrier migration write estimate overflows")
	}
	return noteCarrierFixedBytes + 2*uint64(text), nil
}
