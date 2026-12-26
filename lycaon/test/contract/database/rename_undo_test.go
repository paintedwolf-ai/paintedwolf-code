package database

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// foreignEdit changes the project after an agent's edits are prepared and
// before the first of them is made.
type foreignEdit struct {
	*projectsource.SourceMutationService
	make func()
}

func (f foreignEdit) PrepareEffects(ctx context.Context, memory sourceeffect.Memory, plans []sourceeffect.Plan) (sourceeffect.PendingEffects, error) {
	pending, err := f.SourceMutationService.PrepareEffects(ctx, memory, plans)
	if err == nil {
		f.make()
	}
	return pending, err
}

// The saved plan names the source change of each file it reached, and undoing
// exactly those returns the project to its earlier state. An edit that someone
// else made in between stays.
func TestUndoOfAnAgentRename(t *testing.T) {
	r := newRenameSession(t)
	declared, used := filepath.Join(r.f.Dir, "source.go"), filepath.Join(r.f.Dir, "user.go")
	prepared := r.extend
	for _, tool := range []string{"command", "python"} {
		for _, partial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/partial=%t", tool, partial), func(t *testing.T) {
				mark := "// " + strings.ReplaceAll(t.Name(), "/", " ") + "\n"
				before := map[string]string{
					declared: renameSource + mark,
					used:     "package src\nfunc User(){ Callee() }\n" + mark,
				}
				for path, content := range before {
					testutil.FailErr(t, "seed source", os.WriteFile(path, []byte(content), 0o600))
				}
				after := map[string]string{}
				for path, content := range before {
					after[path] = strings.ReplaceAll(content, "Callee", "Next")
				}
				var ledger *sourceledger.Store
				var service *projectsource.SourceMutationService
				r.extend = func(tc *tools.ToolContext) {
					prepared(tc)
					ledger = tc.Source.SourceLedger.(*sourceledger.Store)
					service = tc.Source.SourceMutations.(*projectsource.SourceMutationService)
					if partial {
						tc.Source.SourceMutations = foreignEdit{service, func() {
							testutil.FailErr(t, "edit second file", os.WriteFile(used, []byte("// foreign\n"+before[used]), 0o600))
						}}
					}
				}
				if partial {
					after[used] = "// foreign\n" + before[used]
				}

				rename := "INSERT INTO rename_requests(snapshot_id,definition_id,new_name) SELECT s.snapshot_id,d.id,'Next' FROM definitions d CROSS JOIN snapshot s WHERE d.name='Callee'"
				if out, ok := r.query(t, tool, rename); ok == partial {
					t.Fatalf("accepted=%t: %s", ok, out)
				}
				expect := func(want map[string]string) {
					t.Helper()
					for path, content := range want {
						if got := readSource(t, path); got != content {
							t.Fatalf("%s is %q, want %q", filepath.Base(path), got, content)
						}
					}
				}
				expect(after)

				undone := r.undoLatestPlan(t, ledger, service)
				want := []string{"source.go", "user.go"}
				if partial {
					want = want[:1]
					before[used] = after[used]
				}
				slices.Sort(undone)
				if !slices.Equal(undone, want) {
					t.Fatalf("the saved plan reached %v, want %v", undone, want)
				}
				expect(before)

				r.extend = prepared
				if name, _ := r.query(t, tool, "SELECT group_concat(name) FROM (SELECT name FROM definitions WHERE name IN ('Callee','Next'))"); name != "Callee" {
					t.Fatalf("after undo the project declares %q", name)
				}
				if out, ok := r.query(t, tool, rename); !ok {
					t.Fatalf("the undone rename could not be made again: %s", out)
				}
				for path, content := range before {
					after[path] = strings.ReplaceAll(content, "Callee", "Next")
				}
				expect(after)
			})
		}
	}
}

// undoLatestPlan restores each file the newest saved plan changed, and returns
// their paths.
func (r *registrySession) undoLatestPlan(t *testing.T, ledger *sourceledger.Store, service *projectsource.SourceMutationService) []string {
	t.Helper()
	ctx := t.Context()
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "memory", err)
	frame := r.latest.Host.Databases
	var entry workspace.Entry
	for _, e := range frame.Entries() {
		if e.RootID() == "root" {
			entry = e
		}
	}
	reviews, err := frame.Reviews(entry.Key, projectpaths.DatabaseBudget{Memory: memory}, nil)
	testutil.FailErr(t, "open saved plans", err)
	defer reviews.Close()
	plans, err := reviews.List(ctx)
	testutil.FailErr(t, "list saved plans", err)
	if len(plans) == 0 {
		t.Fatal("no saved plan")
	}
	current, err := r.registry.Get(ctx, r.sess.ProjectID)
	testutil.FailErr(t, "read project", err)

	var undone []string
	for _, journal := range plans[0].JournalIDs {
		for _, c := range r.sourceChanges(t, journal) {
			version, err := ledger.History.ReadRestorableVersion(ctx, r.sess.ProjectID, c.version)
			testutil.FailErr(t, "read earlier version", err)
			now := textfile.SHA256([]byte(readSource(t, filepath.Join(r.f.Dir, c.path))))
			_, err = service.Versions.Restore(ctx, uuid.NewString(), current, projectsource.SourceVersionRestoreRequest{
				Version: version, FileID: c.file, RootID: "root", Path: c.path,
				Base:      api.SourceTip{State: api.SourceTipStateContent, Sha256: now},
				SessionID: r.sess.ID, Turn: 2,
			})
			testutil.FailErr(t, "restore earlier version", err)
			undone = append(undone, c.path)
		}
	}
	return undone
}

type sourceChange struct{ file, version, path string }

func (r *registrySession) sourceChanges(t *testing.T, journal string) []sourceChange {
	t.Helper()
	rows, err := r.f.Database.QueryContext(t.Context(), `SELECT e.file_id,e.before_version_id,e.path FROM source_effects e JOIN source_operations o ON e.operation_id=o.id WHERE o.project_id=? AND o.session_id=? AND e.root_id='root' AND o.operation_key=?`, r.sess.ProjectID, r.sess.ID, journal)
	testutil.FailErr(t, "find source change", err)
	defer func() { _ = rows.Close() }()
	var changes []sourceChange
	for rows.Next() {
		var c sourceChange
		testutil.FailErr(t, "read source change", rows.Scan(&c.file, &c.version, &c.path))
		changes = append(changes, c)
	}
	testutil.FailErr(t, "read source changes", rows.Err())
	return changes
}
