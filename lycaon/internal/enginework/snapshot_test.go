package enginework

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestSnapshotSettingIsOffUnlessSet(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		settings string
		want     bool
	}{
		{"", false},
		{"theme: dark\n", false},
		{"diagnostics:\n  work_snapshot: false\n", false},
		{"theme: dark\ndiagnostics:\n  work_snapshot: true\n", true},
	}
	for _, tc := range cases {
		path := filepath.Join(dir, SettingsName)
		_ = os.Remove(path)
		if tc.settings != "" {
			testutil.FailErr(t, "write settings", os.WriteFile(path, []byte(tc.settings), 0o600))
		}
		got, err := SnapshotEnabled(dir)
		testutil.FailErr(t, "read setting", err)
		if got != tc.want {
			t.Fatalf("settings %q enabled %v, want %v", tc.settings, got, tc.want)
		}
	}
}

// The snapshot is private, and a counted change publishes a document with a
// higher sequence.
func TestSnapshotPublishesHigherSequenceOnChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), SnapshotName)
	written := make(chan int64, 16)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- writeSnapshots(ctx, path, func(sequence int64) { written <- sequence }) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("snapshot writer returned %v", err)
		}
	})

	first := <-written
	info, err := os.Stat(path)
	testutil.FailErr(t, "stat snapshot", err)
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("snapshot mode %o, want 600", mode)
	}
	workcount.For("enginework_snapshot_test").Inc("change")
	next := <-written
	for next < workcount.Sequence() {
		next = <-written
	}
	if next <= first {
		t.Fatalf("sequence %d after a change, first %d", next, first)
	}
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read snapshot", err)
	var doc wire.EngineWork
	testutil.FailErr(t, "decode snapshot", json.Unmarshal(raw, &doc))
	if doc.Sequence < next || doc.Counters["enginework_snapshot_test"]["change"] != 1 {
		t.Fatalf("snapshot sequence %d and change count %d", doc.Sequence, doc.Counters["enginework_snapshot_test"]["change"])
	}
}
