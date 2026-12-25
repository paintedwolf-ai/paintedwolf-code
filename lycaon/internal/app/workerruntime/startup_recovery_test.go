package workerruntime

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
)

func seedOrphanedCheckpointLease(t *testing.T, stateRoot string) (gitBackingDir, storeRoot, leaseID string) {
	t.Helper()
	const oid = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	gitBackingDir = filepath.Join(stateRoot, "privategit")
	initMgr, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: gitBackingDir})
	testutil.FailErr(t, "init privategit manager", err)
	storeRoot = initMgr.Store().RootDir()
	shardDir := filepath.Join(storeRoot, "objects", oid[:2])
	testutil.FailErr(t, "mkdir object shard", os.MkdirAll(shardDir, 0o755))
	testutil.FailErr(t, "write loose object", os.WriteFile(filepath.Join(shardDir, oid[2:]), []byte("object-bytes"), 0o444))

	// Reopen manager so retained stock counts the loose object on disk.
	gitMgr, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: gitBackingDir})
	testutil.FailErr(t, "open privategit manager", err)
	if got := gitMgr.Store().Metrics().RetainedObjects; got != 1 {
		t.Fatalf("seeded RetainedObjects = %d, want 1", got)
	}
	leaseID, err = gitMgr.Store().RetainForCheckpoint("cp-orphan", []string{oid})
	testutil.FailErr(t, "retain orphan checkpoint", err)
	// Ensure recovery directories exist under stateRoot.
	_, err = newWorkerRecovery(stateRoot, nil)
	testutil.FailErr(t, "init worker recovery dirs", err)
	return gitBackingDir, storeRoot, leaseID
}

func listLeaseFiles(t *testing.T, storeRoot string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(storeRoot, "leases"))
	testutil.FailErr(t, "read leases dir", err)
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			out = append(out, strings.TrimSuffix(e.Name(), ".json"))
		}
	}
	slices.Sort(out)
	return out
}

func TestWorkerStartupSurvivesDamagedRetentionRecordsAndRecoversNextStart(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		inject func(t *testing.T, stateRoot, storeRoot string) (repair func())
	}{
		{
			name: "unreadable_claim",
			inject: func(t *testing.T, stateRoot, _ string) func() {
				claimPath := filepath.Join(enginepaths.WorkerRecoveryRootUnder(stateRoot), "state", "retention", "claim-corrupt.json")
				testutil.FailErr(t, "write corrupt claim", os.WriteFile(claimPath, []byte("{"), 0o600))
				return func() { testutil.FailErr(t, "remove corrupt claim", os.Remove(claimPath)) }
			},
		},
		{
			name: "unreadable_lease",
			inject: func(t *testing.T, _, storeRoot string) func() {
				leasePath := filepath.Join(storeRoot, "leases", "lease-checkpoint-000099.json")
				testutil.FailErr(t, "write corrupt lease", os.WriteFile(leasePath, []byte("{"), 0o600))
				return func() { testutil.FailErr(t, "remove corrupt lease", os.Remove(leasePath)) }
			},
		},
		{
			name: "lease_cannot_be_removed",
			inject: func(t *testing.T, _, storeRoot string) func() {
				leasesDir := filepath.Join(storeRoot, "leases")
				testutil.FailErr(t, "chmod leases read-only", os.Chmod(leasesDir, 0o500))
				t.Cleanup(func() { _ = os.Chmod(leasesDir, 0o700) })
				return func() { testutil.FailErr(t, "restore leases permissions", os.Chmod(leasesDir, 0o700)) }
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateRoot := t.TempDir()
			gitBackingDir, storeRoot, orphanLeaseID := seedOrphanedCheckpointLease(t, stateRoot)
			repair := tc.inject(t, stateRoot, storeRoot)

			// Real startup path (build_infra privategit.NewManager + BuildWorkers newWorkerRecovery)
			// must succeed and release/collect nothing while the record is damaged.
			gitMgr1, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: gitBackingDir})
			testutil.FailErr(t, "start privategit manager with damaged record", err)
			coord1, err := newWorkerRecovery(stateRoot, gitMgr1)
			testutil.FailErr(t, "start worker recovery with damaged record", err)
			if leases := listLeaseFiles(t, gitMgr1.Store().RootDir()); !slices.Contains(leases, orphanLeaseID) {
				t.Fatalf("orphan lease %s was released despite damaged record; leases=%v", orphanLeaseID, leases)
			}
			_, _ = coord1.CollectGarbage(t.Context())
			if got := gitMgr1.Store().Metrics().RetainedObjects; got == 0 {
				t.Fatalf("expected git objects retained while damaged record prevented reconciliation")
			}

			// Repair the record; the next start clears the orphan lease and GC reclaims its objects.
			repair()
			gitMgr2, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: gitBackingDir})
			testutil.FailErr(t, "restart privategit manager after repair", err)
			coord2, err := newWorkerRecovery(stateRoot, gitMgr2)
			testutil.FailErr(t, "restart worker recovery after repair", err)
			if leases := listLeaseFiles(t, gitMgr2.Store().RootDir()); len(leases) != 0 {
				t.Fatalf("leases after repaired restart = %v, want empty", leases)
			}
			_, err = coord2.CollectGarbage(t.Context())
			testutil.FailErr(t, "collect garbage after repaired restart", err)
			if got := gitMgr2.Store().Metrics().RetainedObjects; got != 0 {
				t.Fatalf("RetainedObjects after repaired restart + GC = %d, want 0", got)
			}
		})
	}
}
