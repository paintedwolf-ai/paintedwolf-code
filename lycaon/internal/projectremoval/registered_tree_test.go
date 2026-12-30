package projectremoval

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestRecoveryRespectsNestedProjectBindings(t *testing.T) {
	for _, scenario := range []string{"nested", "linked", "sibling"} {
		t.Run(scenario, func(t *testing.T) {
			owner, _, _ := fixture(t)
			reg := projecttest.NewRegistry(t)
			ctx := t.Context()
			row, err := reg.Create(ctx, project.CreateParams{Draft: true})
			testutil.FailErr(t, "create draft", err)
			base, err := configdir.UserConfigDir()
			testutil.FailErr(t, "state directory", err)
			m := ManagedFiles{DataDir: base, Projects: reg}
			owner.Projects, owner.Managed = reg, m
			root := row.Roots[0].Path
			nested := filepath.Join(root, "saved")
			testutil.FailErr(t, "nested", os.Mkdir(nested, 0700))
			result := wire.ProjectRemovalResult{OperationID: uuid.NewString(), ProjectID: row.ID, ProjectState: "unknown", ManagedFilesState: wire.ManagedFilesStatePending}
			testutil.FailErr(t, "begin", owner.Store.begin(ctx, record{ProjectID: row.ID, Request: "{}", Result: result}))
			testutil.FailErr(t, "prepare", m.Prepare(ctx, row, result.OperationID))
			testutil.FailErr(t, "delete row", reg.Delete(ctx, row.ID))

			binding := nested
			want := wire.ManagedFilesStateRetained
			switch scenario {
			case "linked":
				binding = filepath.Join(t.TempDir(), "alias")
				testutil.FailErr(t, "link root", os.Symlink(nested, binding))
			case "sibling":
				binding = root + "-other"
				testutil.FailErr(t, "sibling", os.Mkdir(binding, 0700))
				want = wire.ManagedFilesStateRemoved
			}
			_, err = projecttest.CreateWithRoot(ctx, reg, binding)
			testutil.FailErr(t, "attach before recovery", err)
			work := filepath.Join(binding, "work")
			testutil.FailErr(t, "write", os.WriteFile(work, []byte("saved"), 0600))
			testutil.FailErr(t, "recover", owner.Recover(ctx))
			testutil.FailErr(t, "recover again", owner.Recover(ctx))
			got, err := owner.Result(ctx, row.ID, result.OperationID)
			testutil.FailErr(t, "receipt", err)
			body, err := os.ReadFile(work)
			if err != nil || string(body) != "saved" || got.ManagedFilesState != want {
				t.Fatalf("saved work %q (%v), state %v, want %v", body, err, got.ManagedFilesState, want)
			}
			if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) != (want == wire.ManagedFilesStateRemoved) {
				t.Fatalf("draft after recovery: %v", err)
			}
		})
	}
}

func TestSavedProjectUnderItsOwnDataSurvivesRemoval(t *testing.T) {
	o, reg, id := fixture(t)
	base := t.TempDir()
	o.Managed = ManagedFiles{DataDir: base, Projects: reg}
	dir := filepath.Join(project.HostDataDir(base, id), "saved")
	reg.rows[id].Roots = []project.Root{{Path: dir, IsPrimary: true, Kind: project.RootKindAttached}}
	testutil.FailErr(t, "directory", os.MkdirAll(dir, 0700))
	file := filepath.Join(dir, "work")
	testutil.FailErr(t, "save", os.WriteFile(file, []byte("saved"), 0600))
	result, err := o.Remove(t.Context(), id, review(t, o, id))
	testutil.FailErr(t, "remove project", err)
	body, err := os.ReadFile(file)
	if err != nil || string(body) != "saved" || result.ManagedFilesState != wire.ManagedFilesStateRetained {
		t.Fatalf("work %q (%v), receipt %+v", body, err, result)
	}
}
