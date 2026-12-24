package editordoc

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// fileObservers are the ways the app looks at a file by itself.
var fileObservers = map[string]func(context.Context, *stepFixture) error{
	"nobody": func(context.Context, *stepFixture) error { return nil },
	"the watcher, told of the path": func(ctx context.Context, f *stepFixture) error {
		return f.service.ObserveExternal(ctx, f.project, []PathRef{{RootID: f.rootID, Path: "a.txt"}})
	},
	"the watcher, told of everything": func(ctx context.Context, f *stepFixture) error {
		return f.service.ObserveExternal(ctx, f.project, nil)
	},
	"a window that has it open": func(ctx context.Context, f *stepFixture) error { return f.observe(ctx) },
	"another window opening it": func(ctx context.Context, f *stepFixture) error {
		_, err := f.service.Open(ctx, f.project, "a.txt", f.rootID, "", "window", nil)
		return err
	},
}

// history lists who changed the project's files, oldest first.
func (f *stepFixture) history(t *testing.T) []string {
	t.Helper()
	return stepGate{f: f}.names(t, `SELECT e.op||' '||e.path||' by '||o.origin||' '||o.session_id
 FROM source_effects e JOIN source_operations o ON o.id=e.operation_id ORDER BY e.ordinal`)
}

// A save that stopped after writing its file left the app's own bytes there.
// Whoever looks at the file before the save is finished, history says who
// changed it, once, as if the save had not stopped.
func TestTheAppsOwnWriteIsNoOutsideChange(t *testing.T) {
	stops := map[string]MutationStatus{"recording the write": MutationFileApplied, "recording the change": MutationComplete}
	finishes := map[string]func(context.Context, *stepFixture, func(context.Context) error) error{
		"the same request": func(ctx context.Context, _ *stepFixture, request func(context.Context) error) error {
			return request(ctx)
		},
		"recovery": func(ctx context.Context, f *stepFixture, _ func(context.Context) error) error {
			return f.service.Recover(ctx)
		},
	}
	for _, name := range []string{"saving", "saving a removed file", "an agent's edit", "solving a conflict"} {
		arrange := documentOperations[name]
		whole := newStepFixture(t)
		testutil.FailErr(t, name, arrange(t, whole)(t.Context()))
		wantHistory, wantView := whole.history(t), whole.view(t)
		for stop, status := range stops {
			for observer, observe := range fileObservers {
				for finish, complete := range finishes {
					t.Run(name+"/"+stop+"/"+observer+"/"+finish, func(t *testing.T) {
						f := newStepFixture(t)
						request := arrange(t, f)
						gate := stepGate{f: f}
						gate.exec(t, `CREATE TRIGGER stop_save BEFORE UPDATE ON editor_mutations WHEN NEW.status='`+string(status)+`' BEGIN SELECT RAISE(ABORT,'stopped'); END`)
						if err := request(t.Context()); err == nil {
							t.Fatal("the save did not stop")
						}
						if disk := f.disk(t, "a.txt"); disk != wantView.files["a.txt"] {
							t.Fatalf("the save stopped before its write: %q", disk)
						}
						observed := observe(t.Context(), f)
						gate.exec(t, `DROP TRIGGER stop_save`)
						finished := complete(t.Context(), f, request)
						if history := f.history(t); !slices.Equal(history, wantHistory) {
							t.Errorf("history %q, want %q", history, wantHistory)
						}
						if got := f.view(t); !got.equal(wantView) {
							t.Errorf("left %v, want %v", got, wantView)
						}
						testutil.FailErr(t, "look at the file and finish the save", errors.Join(observed, finished))
					})
				}
			}
		}
	}
}
