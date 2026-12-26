package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEvictionNeedsAReadOfEveryApplicableJournalAndProofOfTheFiles(t *testing.T) {
	for _, fault := range []string{"no coordinator", "store unavailable", "unreadable journal", "edit", "matching"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			branches, source := t.TempDir(), t.TempDir()
			const job = "job"
			root := enginepaths.JobBranchDir(branches, source, job)
			testutil.FailErr(t, "create folder", os.MkdirAll(root, 0o700))
			testutil.FailErr(t, "write topology", WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), JobMeta{
				FormatVersion: JobMetaFormatV1, SnapshotComplete: true,
				Roots: []JobMetaRoot{{ID: "root", Label: "root", Path: source, IsPrimary: true}},
			}))
			testutil.FailErr(t, "source", os.WriteFile(filepath.Join(source, "file"), []byte("base"), 0o600))
			m := NewManager(branches, platform.NewSelector(platform.Config{}), Filesystem{})
			body := "base"
			switch fault {
			case "no coordinator":
				m.layeredOnce.Do(func() {})
			case "store unavailable":
				m.WithRecovery(openMaterializedRecovery(t, t.TempDir()))
				m.layeredOnce.Do(func() { m.servicesErr = os.ErrNotExist })
			case "unreadable journal":
				m.WithRecovery(openMaterializedRecovery(t, t.TempDir()))
				other := t.TempDir()
				m.layeredOnce.Do(func() { m.services = &layeredServices{recovery: openMaterializedRecovery(t, other)} })
				path := filepath.Join(other, adapterRuntimeDirName, "recovery", "journals", job+".json")
				testutil.FailErr(t, "damage second journal", os.WriteFile(path, []byte("{"), 0o600))
			case "edit":
				body = "edit"
			}
			path := filepath.Join(root, "file")
			testutil.FailErr(t, "worker file", os.WriteFile(path, []byte(body), 0o600))
			err := m.EvictWorkerBranch(ctx, root, nil)
			got, readErr := os.ReadFile(path)
			if fault == "matching" {
				if err != nil || !errors.Is(readErr, os.ErrNotExist) {
					t.Fatalf("evict verified folder: %v, read: %v", err, readErr)
				}
			} else if !errors.Is(err, ErrBranchRetained) || readErr != nil || string(got) != body {
				t.Fatalf("evict: %v, read: %q, %v", err, got, readErr)
			}
		})
	}
}
