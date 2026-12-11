package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
)

//go:embed session_entry_slots.go
var sessionEntrySlotsImplementation []byte

//go:embed session_entry_slots.sql
var sessionEntrySlotsSQL []byte

//go:embed session_entry_slots_publish.sql
var sessionEntrySlotsPublishSQL []byte

// sessionEntrySlotRows reads each entry's slot and the message filling it,
// before and after the rebuild.
const sessionEntrySlotRows = `SELECT e.id, e.session_id, e.ord, e.created_at, COALESCE(m.id, '')
	FROM session_entries e LEFT JOIN messages m ON m.entry_id = e.id ORDER BY e.id`

// The released resource_kind and resource_id columns had no reader that could
// match them, so the rebuild keeps each entry's slot and drops the pair.
var sessionEntryResourceRetirement = Retirement{
	Table: "session_entries", Capture: sessionEntrySlotRows, Rebuild: sessionEntrySlotRows,
}

// SessionEntrySlots keeps transcript order and indexes model outputs by message.
func SessionEntrySlots() Part {
	source := append(append(append([]byte{}, sessionEntrySlotsImplementation...), sessionEntrySlotsSQL...), sessionEntrySlotsPublishSQL...)
	return Part{
		Source:        source,
		RebuildTables: true,
		Apply:         migrateSessionEntrySlots,
		Writes:        sessionEntrySlotsWrites,
	}
}

func migrateSessionEntrySlots(ctx context.Context, tx *sql.Tx) error {
	triggers, err := suspendTriggers(ctx, tx, "session_entries")
	if err != nil {
		return err
	}
	views, err := suspendViews(ctx, tx)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, string(sessionEntrySlotsSQL)); err != nil {
		return fmt.Errorf("stage session_entries as ordering slots: %w", err)
	}
	if err := DropReleased(ctx, tx, "source-manifests-and-command-records", sessionEntryResourceRetirement); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, string(sessionEntrySlotsPublishSQL)); err != nil {
		return fmt.Errorf("publish session_entries as ordering slots: %w", err)
	}
	return restoreSchemaObjects(ctx, tx, append(views, triggers...))
}

func sessionEntrySlotsWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var bytes uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name IN ('session_entries', 'model_outputs')`).Scan(&bytes); err != nil {
		return 0, err
	}
	return storageSum(bytes, bytes, recoveryStorageWriteBytes)
}
