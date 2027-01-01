package awaittest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
)

// ArmOnWatches stores a wait on the watches that lease's session has under
// handles, as an earlier build left it.
func ArmOnWatches(t testing.TB, store *await.Store, lease await.Lease, handles ...string) await.Lease {
	t.Helper()
	armed, err := store.Arm(t.Context(), lease)
	testutil.FailErr(t, "store the wait", err)
	for _, handle := range handles {
		result, err := store.DB.ExecContext(t.Context(), `INSERT INTO watch_wait_selections (lease_id, watch_id, handle, expires_at)
			SELECT ?, watch_id, handle, expires_at FROM watch_registrations WHERE session_id = ? AND handle = ?`, armed.ID, armed.SessionID, handle)
		testutil.FailErr(t, "store the wait's watch", err)
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("watch %s of the wait: %d rows, %v", handle, n, err)
		}
	}
	return armed
}
