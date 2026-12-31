package layeredfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// persistedJournal reads back the journal a view left in its backing directory.
func persistedJournal(t *testing.T, backingDir string) JournalSnapshot {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(backingDir, "journal", "journal.json"))
	testutil.FailErr(t, "read persisted journal", err)
	snap, err := ParseJournalSnapshot(raw)
	testutil.FailErr(t, "parse persisted journal", err)
	return snap
}

// JournalOperations returns a copy of all recorded structured journal operations in sequence order.
func (c *Core) JournalOperations() []JournalOperation {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]JournalOperation, len(c.state.journal))
	copy(out, c.state.journal)
	return out
}
