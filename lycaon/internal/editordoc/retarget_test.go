package editordoc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFolderRetargetHandlesNonASCIIAndEdgeSpacesInImmediateAndRecoveredPaths(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fromDir   string
		toDir     string
		sibling   string
		recovered bool
	}{
		{
			name:      "non-ascii immediate",
			fromDir:   "café",
			toDir:     "bistro",
			sibling:   "café-other/keep.txt",
			recovered: false,
		},
		{
			name:      "non-ascii recovered",
			fromDir:   "café",
			toDir:     "bistro",
			sibling:   "café-other/keep.txt",
			recovered: true,
		},
		{
			name:      "edge spaces immediate",
			fromDir:   " leading ",
			toDir:     " renamed ",
			sibling:   " leading -other/keep.txt",
			recovered: false,
		},
		{
			name:      "edge spaces recovered",
			fromDir:   " leading ",
			toDir:     " renamed ",
			sibling:   " leading -other/keep.txt",
			recovered: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB := testdbfixture.Open(t, "store.db")
			root := t.TempDir()
			projectID, rootID := testdbseed.DefaultProjectID, uuid.NewString()
			testdbseed.InsertProjectRootWithID(t, sqlDB, projectID, rootID, root)

			inside := tc.fromDir + "/menu.txt"
			nested := tc.fromDir + "/sub/notes.txt"
			for _, rel := range []string{inside, nested, tc.sibling} {
				full := filepath.Join(root, filepath.FromSlash(rel))
				testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o755))
				testutil.FailErr(t, "write", os.WriteFile(full, []byte(rel), 0o644))
			}

			p := &project.Project{
				ID:    projectID,
				Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: root, IsPrimary: true}},
			}
			ledger := sourceledger.New(sqlDB, t.TempDir(), sourceledger.Timing{})
			service := New(NewStore(sqlDB), ledger, ledger.History, fixedRoots{p: p}, documentcore.New)
			closeServiceAtCleanup(t, service)

			ids := map[string]string{}
			for _, rel := range []string{inside, nested, tc.sibling} {
				doc, err := service.Open(t.Context(), p, rel, rootID, "", "window", nil)
				testutil.FailErr(t, "open "+rel, err)
				ids[rel] = doc.ID
			}

			mutations := projectsource.NewSourceMutationService(sqlDB, ledger)
			if tc.recovered {
				_, err := sqlDB.ExecContext(t.Context(), `CREATE TRIGGER stop_move BEFORE UPDATE OF path ON editor_documents BEGIN SELECT RAISE(ABORT,'stopped'); END`)
				testutil.FailErr(t, "stop document updates", err)
			}
			_, err := mutations.Rename(t.Context(), uuid.NewString(), p, projectsource.SourceRenameRequest{
				RootID: rootID, From: tc.fromDir, To: tc.toDir,
			})
			if tc.recovered {
				if err == nil {
					t.Fatal("rename succeeded while document updates were blocked")
				}
				_, err = os.Stat(filepath.Join(root, tc.toDir, "menu.txt"))
				testutil.FailErr(t, "file moved before interruption", err)
				_, err = sqlDB.ExecContext(t.Context(), `DROP TRIGGER stop_move`)
				testutil.FailErr(t, "allow document updates", err)
				err = projectsource.NewSourceMutationService(sqlDB, ledger).Recover(t.Context())
			}
			testutil.FailErr(t, "finish rename", err)

			want := map[string]string{
				inside:     tc.toDir + "/menu.txt",
				nested:     tc.toDir + "/sub/notes.txt",
				tc.sibling: tc.sibling,
			}
			for orig, wantPath := range want {
				doc, err := service.store.Get(t.Context(), ids[orig])
				testutil.FailErr(t, "get retargeted doc", err)
				if doc.Path != wantPath {
					t.Fatalf("doc %q path = %q, want %q", orig, doc.Path, wantPath)
				}
			}
		})
	}
}
