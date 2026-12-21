package sourcecatalog

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCatalogSetClockControlsIncompleteCoverageValidationAndRestores(t *testing.T) {
	var nilCatalog *Catalog
	nilCatalog.SetClock(nil)()

	rootDir := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(rootDir, "a.go"), []byte("package p\n"), 0600))
	root := Root{ID: "r1", Path: rootDir}

	c := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", c.Drain(context.Background())) })

	base := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	now := base
	restore := c.SetClock(func() time.Time { return now })

	snap, err := c.Snapshot(t.Context(), "p1", []Root{root})
	testutil.FailErr(t, "initial catalog snapshot", err)
	if snap.State != StateReady {
		t.Fatalf("initial catalog snapshot state = %v, want %v", snap.State, StateReady)
	}
	if !c.recentlyValidated("p1", root, incompleteCoverageTTL) {
		t.Fatal("frozen clock did not keep prepared root within incompleteCoverageTTL")
	}

	now = base.Add(incompleteCoverageTTL + time.Millisecond)
	if c.recentlyValidated("p1", root, incompleteCoverageTTL) {
		t.Fatal("clock advanced past incompleteCoverageTTL still reported recently validated")
	}

	restore()
	restoreNil := c.SetClock(nil)
	defer restoreNil()
	c.mu.Lock()
	restoredNow := c.now()
	c.mu.Unlock()
	if restoredNow.Equal(now) {
		t.Fatalf("restored clock remained frozen at %v", restoredNow)
	}
}
