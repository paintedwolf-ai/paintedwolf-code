package scan

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
)

func TestFailedScanTransactionDoesNotWakeServices(t *testing.T) {
	store := NewSQLStore(testdbfixture.Open(t, "scan.db"))
	err := store.tx.inTx(t.Context(), func(_ *db.Queries, _ *sql.Tx) error { return errors.New("rollback") })
	if err == nil {
		t.Fatal("failed transaction committed")
	}
	select {
	case <-store.Runs.Changed.Wake():
		t.Fatal("rollback woke runner")
	case <-store.Series.Changed.Wake():
		t.Fatal("rollback woke cadence")
	default:
	}

	// Positive control: a committed transaction wakes both runner and cadence.
	if err := store.tx.inTx(t.Context(), func(_ *db.Queries, _ *sql.Tx) error { return nil }); err != nil {
		t.Fatalf("committed transaction failed: %v", err)
	}
	select {
	case <-store.Runs.Changed.Wake():
	default:
		t.Fatal("commit did not wake runner")
	}
	select {
	case <-store.Series.Changed.Wake():
	default:
		t.Fatal("commit did not wake cadence")
	}
}
