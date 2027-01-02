package privategit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPersistStoreLeaseRefusesRecordExceedingReaderLimit(t *testing.T) {
	t.Parallel()
	storeRoot := filepath.Join(t.TempDir(), "retained-store")
	store, err := NewRetainedObjectStoreContext(t.Context(), storeRoot)
	testutil.FailErr(t, "open store", err)

	// Build a lease record whose JSON payload exceeds maxPersistedLeaseRecordBytes (16 MiB).
	// Each 40-char hex OID plus quotes and comma is 43 bytes -> ~400,000 OIDs > 16 MiB.
	const count = 400_000
	oids := make(map[string]struct{}, count)
	for i := range count {
		oids[fmt.Sprintf("%040x", i)] = struct{}{}
	}
	rec := &leaseRecord{
		id:     "lease-checkpoint-999999",
		kind:   "checkpoint",
		holder: "cp-oversized",
		oids:   oids,
	}

	store.mu.Lock()
	err = persistStoreLeaseRecordLocked(store, rec)
	store.mu.Unlock()
	if !errors.Is(err, ErrCorruptObjectStore) {
		t.Fatalf("persistStoreLeaseRecordLocked oversized err = %v, want ErrCorruptObjectStore", err)
	}
	if _, statErr := os.Stat(storeLeaseRecordPath(store, rec.id)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("oversized lease record was written to disk: statErr=%v", statErr)
	}
}
