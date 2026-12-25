package projectremoval

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// forEachSubject runs a test on the removal of a project and of one of its two folders.
func forEachSubject(t *testing.T, test func(t *testing.T, o *Owner, reg *registry, projectID, rootID string)) {
	for _, folder := range []bool{false, true} {
		t.Run(map[bool]string{false: "project", true: "folder"}[folder], func(t *testing.T) {
			o, reg, id := fixture(t)
			reg.rows[id].Roots = []project.Root{{ID: uuid.NewString(), IsPrimary: true}, {ID: uuid.NewString()}}
			rootID := ""
			if folder {
				rootID = reg.rows[id].Roots[0].ID
			}
			test(t, o, reg, id, rootID)
		})
	}
}

// requireRegistry holds the registry to the removal of exactly the subject, or to nothing removed.
func requireRegistry(t *testing.T, reg *registry, projectID, rootID string, gone bool) {
	t.Helper()
	p, found := reg.rows[projectID]
	switch {
	case !gone:
		if !found || len(p.Roots) != 2 {
			t.Fatalf("project = %+v; want it and both folders kept", p)
		}
	case rootID == "":
		if found {
			t.Fatal("project is still there")
		}
	case !found || len(p.Roots) != 1 || p.Roots[0].ID == rootID:
		t.Fatalf("project = %+v; want only the folder gone", p)
	}
}

func requireSettled(t *testing.T, result wire.ProjectRemovalResult, rootID string, gone bool) {
	t.Helper()
	projectState, rootState := "retained", ""
	switch {
	case rootID != "" && gone:
		rootState = "removed"
	case rootID != "":
		rootState = "retained"
	case gone:
		projectState = "deleted"
	}
	if result.Progress != nil || result.RootID != rootID || result.ProjectState != projectState || result.RootState != rootState {
		t.Fatalf("result = %+v; want project %q and folder %q", result, projectState, rootState)
	}
}

// An engine can stop at any step of a removal. The next start says what became
// of it and repeats nothing, and a removal that did not happen can be asked for again.
func TestRestartAtEveryStep(t *testing.T) {
	steps := []struct {
		name string
		gone bool
		told []string
	}{
		{name: "accepted"},
		{name: "work found"},
		{name: "files recorded", told: []string{"a/note.txt"}},
		{name: "removed", gone: true, told: []string{"a/note.txt"}},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			forEachSubject(t, func(t *testing.T, o *Owner, reg *registry, id, rootID string) {
				remove := o.Delete
				stopped := make(chan struct{})
				o.Run = func(ctx context.Context, work func(context.Context)) {
					go func() {
						defer close(stopped)
						if step.name != "accepted" {
							work(context.WithoutCancel(ctx))
						}
					}()
				}
				o.Delete = func(ctx context.Context, removal Removal) error {
					if len(step.told) > 0 {
						testutil.FailErr(t, "record the files", removal.LeavesChanged(step.told))
					}
					if step.gone {
						testutil.FailErr(t, "remove", remove(ctx, removal))
					}
					runtime.Goexit()
					return nil
				}
				req := wire.ProjectRemovalRequest{OperationID: uuid.NewString(), RootID: rootID, Force: true}
				_, err := o.Remove(t.Context(), id, req)
				testutil.FailErr(t, "accept", err)
				<-stopped

				calls := 0
				next := &Owner{Run: func(ctx context.Context, work func(context.Context)) { work(ctx) }, Projects: reg, Store: NewStore(o.Store.database)}
				next.Delete = func(ctx context.Context, removal Removal) error { calls++; return remove(ctx, removal) }
				testutil.FailErr(t, "recover", next.Recover(t.Context()))
				row, found, err := next.Store.read(t.Context(), req.OperationID)
				testutil.FailErr(t, "read the record", err)
				if !found || !row.Settled || row.Result.FailureCode != "removal_interrupted" || row.Result.Reason == "" {
					t.Fatalf("record = %+v; want it settled as interrupted", row)
				}
				again, err := next.Remove(t.Context(), id, req)
				testutil.FailErr(t, "send the request again", err)
				for _, result := range []wire.ProjectRemovalResult{row.Result, again} {
					requireSettled(t, result, rootID, step.gone)
					if !slices.Equal(result.MergedFiles, step.told) {
						t.Fatalf("files named = %q; want %q", result.MergedFiles, step.told)
					}
				}
				if calls != 0 {
					t.Fatal("the restart repeated the removal")
				}
				requireRegistry(t, reg, id, rootID, step.gone)
				if step.gone {
					return
				}
				req.OperationID = uuid.NewString()
				result, err := next.Remove(t.Context(), id, req)
				testutil.FailErr(t, "ask again", err)
				requireSettled(t, result, rootID, true)
				requireRegistry(t, reg, id, rootID, true)
			})
		})
	}
}

// The same request, sent while it runs and after it has settled, removes once.
func TestTheSameRequestRemovesOnce(t *testing.T) {
	forEachSubject(t, func(t *testing.T, o *Owner, reg *registry, id, rootID string) {
		remove := o.Delete
		entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		o.Run = func(ctx context.Context, work func(context.Context)) {
			go func() { defer close(done); work(context.WithoutCancel(ctx)) }()
		}
		calls := 0
		o.Delete = func(ctx context.Context, removal Removal) error {
			calls++
			close(entered)
			<-release
			return remove(ctx, removal)
		}
		req := wire.ProjectRemovalRequest{OperationID: uuid.NewString(), RootID: rootID}
		first, err := o.Remove(t.Context(), id, req)
		testutil.FailErr(t, "remove", err)
		<-entered
		running, err := o.Remove(t.Context(), id, req)
		testutil.FailErr(t, "send again while it runs", err)
		if first.Progress == nil || running.Progress == nil || running.RootID != rootID {
			t.Fatalf("answers while it runs = %+v, %+v", first, running)
		}
		close(release)
		<-done
		settled, err := o.Remove(t.Context(), id, req)
		testutil.FailErr(t, "send again after it settled", err)
		requireSettled(t, settled, rootID, true)
		requireRegistry(t, reg, id, rootID, true)
		if calls != 1 {
			t.Fatalf("removals = %d; want one", calls)
		}
		req.RootID = uuid.NewString()
		if _, err := o.Remove(t.Context(), id, req); !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("same id for another folder = %v; want a conflict", err)
		}
	})
}

// A folder removal that could not succeed is refused and leaves no record.
func TestFolderRemovalIsRefusedBeforeItIsRecorded(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*project.Project, *wire.ProjectRemovalRequest)
		want   error
	}{
		"another project": {func(p *project.Project, _ *wire.ProjectRemovalRequest) { p.Roots = nil }, project.ErrRootNotFound},
		"draft":           {func(p *project.Project, _ *wire.ProjectRemovalRequest) { p.IsDraft = true }, project.ErrDraftRootImmutable},
		"extensions":      {func(_ *project.Project, req *wire.ProjectRemovalRequest) { req.RemoveExtensions = []string{"acme/one"} }, ErrInvalidSelection},
	} {
		t.Run(name, func(t *testing.T) {
			o, reg, id := fixture(t)
			reg.rows[id].Roots = []project.Root{{ID: uuid.NewString()}}
			req := wire.ProjectRemovalRequest{OperationID: uuid.NewString(), RootID: reg.rows[id].Roots[0].ID}
			c.change(reg.rows[id], &req)
			if _, err := o.Remove(t.Context(), id, req); !errors.Is(err, c.want) {
				t.Fatalf("removal = %v; want %v", err, c.want)
			}
			if _, found, err := o.Store.read(t.Context(), req.OperationID); err != nil || found {
				t.Fatalf("recorded = %v, %v", found, err)
			}
		})
	}
}

// A failed folder removal says whether the project still has the folder, and keeps the files it named.
func TestFailedFolderRemovalReportsTheObservedFolder(t *testing.T) {
	for _, state := range []string{"retained", "removed", "unknown"} {
		t.Run(state, func(t *testing.T) {
			o, reg, id := fixture(t)
			rootID := uuid.NewString()
			reg.rows[id].Roots = []project.Root{{ID: rootID}}
			o.Delete = func(_ context.Context, removal Removal) error {
				testutil.FailErr(t, "record the files", removal.LeavesChanged([]string{"note.txt"}))
				switch state {
				case "removed":
					reg.remove(removal)
				case "unknown":
					reg.getError = errors.New("registry unavailable")
				}
				return &Failure{Code: wire.ApiErrorCodeProjectBusy, Message: "busy"}
			}
			result, err := o.Remove(t.Context(), id, wire.ProjectRemovalRequest{OperationID: uuid.NewString(), RootID: rootID})
			testutil.FailErr(t, "remove", err)
			if result.RootState != state || result.CleanupState != "not_requested" || !slices.Equal(result.MergedFiles, []string{"note.txt"}) {
				t.Fatalf("result = %+v; want folder %s", result, state)
			}
			if kept := state == "retained"; kept != (result.FailureCode == string(wire.ApiErrorCodeProjectBusy)) {
				t.Fatalf("failure = %q for a folder %s", result.FailureCode, state)
			}
		})
	}
}
