package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A mounted folder holds nothing once its mount is gone. Whatever its records say, settling its
// runtime either marks it to be rebuilt or is refused: it never passes for a folder with its files.
func TestAFolderThatWasMountedIsNeverTakenForComplete(t *testing.T) {
	complete := func(kind adapter.PreparationKind) JobMeta {
		return JobMeta{FormatVersion: JobMetaFormatV2, SnapshotComplete: true,
			Roots:              []JobMetaRoot{{ID: "primary", Path: "/project", Label: "primary", IsPrimary: true}},
			JobMetaPreparation: JobMetaPreparation{PreparationKind: kind}, JobMetaLineage: JobMetaLineage{ViewID: "view"},
		}
	}
	for state, meta := range map[string]JobMeta{
		"mounted": complete(adapter.PreparationMounted),
		"copied":  complete(adapter.PreparationMaterialized),
	} {
		for _, identity := range []string{"missing", "of a mount", "of no mount"} {
			t.Run(fmt.Sprintf("%s folder, identity %s", state, identity), func(t *testing.T) {
				stateRoot := t.TempDir()
				branches := filepath.Join(stateRoot, "branches")
				root := filepath.Join(branches, "project", "job")
				testutil.FailErr(t, "make the folder", os.MkdirAll(root, 0o700))
				metaDir := enginepaths.MetaDirForBranchRoot(root)
				testutil.FailErr(t, "make its records", os.MkdirAll(metaDir, 0o700))
				testutil.FailErr(t, "write its record", WriteJobMeta(metaDir, meta))
				coord := openMaterializedRecovery(t, branches)
				if identity != "missing" {
					testutil.FailErr(t, "record the view", coord.RecordMountIdentity(recovery.MountIdentityRecord{
						WorkerID: "job", ViewID: "view", RuntimeViewDir: filepath.Join(branches, "runtime"), Mounted: identity == "of a mount",
					}))
				}
				_, rebuild, err := recordedViewForBranch(coord, stateRoot, "job", root, func(string) ([]adapter.RecordedConnection, error) { return nil, nil })
				if state == "mounted" && !rebuild && err == nil {
					t.Fatal("the folder passes for complete")
				}
				if state == "copied" && identity != "of a mount" && (rebuild || err != nil) {
					t.Fatalf("a complete copy: rebuild=%v err=%v", rebuild, err)
				}
			})
		}
	}
}
