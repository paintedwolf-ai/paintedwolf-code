package sandbox

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type reconcilePaths map[string]map[string]bool

func (r reconcilePaths) Allowed(_ context.Context, sessionID, _, relPath string) (bool, error) {
	return r[sessionID][relPath], nil
}

// A conflict path outside a profile's write scope is writable exactly when
// the profile declares merge_reconcile_writes, whatever the profile's id.
func TestMergeReconcileWritesFollowProfileDeclaration(t *testing.T) {
	profiles, err := LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles failed", err)
	const conflict = "outside/conflict.txt"
	for _, bundled := range profiles {
		for _, declared := range []bool{false, true} {
			profile := bundled
			profile.WriteGlobs = []string{"inside/**"}
			profile.MergeReconcileWrites = declared
			b := NewBoundary(Config{}, []ToolProfile{profile})
			dir := t.TempDir()
			b.SetMergeReconcileAllowlister(reconcilePaths{"s1": {conflict: true}})
			ctx := WithSessionID(context.Background(), "s1")
			err := b.AssertWriteScope(ctx, dir, conflict, profile.ID)
			if declared && err != nil {
				t.Fatalf("%s declaring merge_reconcile_writes: conflict write refused: %v", profile.ID, err)
			}
			if !declared && err == nil {
				t.Fatalf("%s without merge_reconcile_writes: conflict write allowed", profile.ID)
			}
			other := WithSessionID(context.Background(), "s2")
			if err := b.AssertWriteScope(other, dir, conflict, profile.ID); err == nil {
				t.Fatalf("%s: conflict path of another session allowed", profile.ID)
			}
		}
	}
}
