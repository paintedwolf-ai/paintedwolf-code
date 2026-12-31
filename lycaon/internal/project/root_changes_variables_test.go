package project_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

// FP02 acceptance: attach my.app then my-app; detach my.app; my-app keeps
// $my_app_2; attaching a new folder labelled my_app does NOT receive $my_app
// in this engine run; renaming one folder never changes a neighbor's variable.
func TestFP02NeighborStabilityAndRetiredVariableAvoidance(t *testing.T) {
	ctx := t.Context()
	reg := projecttest.NewRegistry(t)
	var history projectroot.History
	reg.SetRootHistory(&history)

	dir1, dir2, dir3 := t.TempDir(), t.TempDir(), t.TempDir()
	created, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{
			{Path: dir1, Label: "my.app"},
			{Path: dir2, Label: "my-app"},
		},
	})
	testutil.FailErr(t, "create project", err)
	if created.Roots[0].Variable != "my_app" || created.Roots[1].Variable != "my_app_2" {
		t.Fatalf("initial variables = %q, %q; want my_app, my_app_2", created.Roots[0].Variable, created.Roots[1].Variable)
	}

	// Detach my.app and record in history.
	detached, err := reg.DetachRoot(ctx, created.ID, created.Roots[0].ID)
	testutil.FailErr(t, "detach my.app", err)
	history.Record(created.ID, detached.Before.SourceRoots(), detached.After.SourceRoots())

	// Neighbor my-app MUST keep $my_app_2.
	if len(detached.After.Roots) != 1 || detached.After.Roots[0].Variable != "my_app_2" {
		t.Fatalf("neighbor variable after detach = %+v, want my_app_2", detached.After.Roots)
	}

	// Attaching a new folder labelled my_app must NOT reuse retired $my_app in this engine run.
	attached, err := reg.AttachRoot(ctx, created.ID, project.AttachRootParams{
		Path:  dir3,
		Label: "my_app",
	})
	testutil.FailErr(t, "attach my_app", err)
	if attached.Added.Variable == "my_app" {
		t.Fatalf("new attach reused retired variable %q", attached.Added.Variable)
	}
	if attached.Added.Variable != "my_app_3" {
		t.Fatalf("new attach variable = %q, want my_app_3", attached.Added.Variable)
	}
	history.Record(created.ID, attached.Before.SourceRoots(), attached.After.SourceRoots())

	// Renaming my_app -> portal must not change my-app's stored variable ($my_app_2).
	portal := "portal"
	renamed, err := reg.PatchRoot(ctx, created.ID, attached.Added.ID, project.PatchRootParams{Label: &portal})
	testutil.FailErr(t, "rename my_app", err)
	history.Record(created.ID, renamed.Before.SourceRoots(), renamed.After.SourceRoots())

	var gotNeighbor, gotRenamed string
	for _, r := range renamed.After.Roots {
		switch r.Label {
		case "my-app":
			gotNeighbor = r.Variable
		case "portal":
			gotRenamed = r.Variable
		}
	}
	if gotNeighbor != "my_app_2" {
		t.Fatalf("neighbor variable changed on rename: got %q want my_app_2", gotNeighbor)
	}
	if gotRenamed != "portal" {
		t.Fatalf("renamed variable = %q want portal", gotRenamed)
	}

	// Reload (reopen) preserves all stored variable names.
	reopened, err := reg.Get(ctx, created.ID)
	testutil.FailErr(t, "reopen project", err)
	if len(reopened.Roots) != 2 {
		t.Fatalf("reopened roots = %d", len(reopened.Roots))
	}
	for _, r := range reopened.Roots {
		if r.Label == "my-app" && r.Variable != "my_app_2" {
			t.Fatalf("reopened my-app variable = %q", r.Variable)
		}
		if r.Label == "portal" && r.Variable != "portal" {
			t.Fatalf("reopened portal variable = %q", r.Variable)
		}
	}
}

// Review 010-root-history-and-reuse: verify that SQLRegistry itself serializes
// retirement across commit and next allocation even without an external
// EnqueueRootsChangedKick call, including promotion and failed-commit safety.
func TestFP02RegistrySerializesRetirementWithoutExternalKickAndIgnoresFailedCommits(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	store := testdbfixture.Open(t, "root-retirement.db")
	reg := project.NewSQLRegistry(store)
	outbox := &failableProjectOutbox{Outbox: eventoutbox.New(store, events.NewMemoryHub())}
	reg.SetEventOutbox(outbox)
	// Intentionally do NOT call SetRootHistory or EnqueueRootsChangedKick:
	// SQLRegistry's own retiredVars protects the interval between
	// commit and next allocation.

	dir1, dir2, dir3 := t.TempDir(), t.TempDir(), t.TempDir()
	created, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{
			{Path: dir1, Label: "my.app"},
			{Path: dir2, Label: "other"},
		},
	})
	testutil.FailErr(t, "create project", err)

	// A failed rename (duplicate label "other") must NOT retire $my_app.
	dup := "other"
	if _, err := reg.PatchRoot(ctx, created.ID, created.Roots[0].ID, project.PatchRootParams{Label: &dup}); err == nil {
		t.Fatal("expected duplicate-label rename to fail")
	}
	if _, retired := reg.RetiredVariables(created.ID)["my_app"]; retired {
		t.Fatal("duplicate-label rename unexpectedly retired my_app")
	}

	// A late commit failure on PatchRoot (after variable allocation and SQL
	// update, failing at outbox enqueue before tx.Commit) must NOT retire $my_app.
	outbox.fail = errors.New("outbox unavailable")
	renamed := "portal"
	if _, err := reg.PatchRoot(ctx, created.ID, created.Roots[0].ID, project.PatchRootParams{Label: &renamed}); !errors.Is(err, outbox.fail) {
		t.Fatalf("late-failing rename error = %v, want %v", err, outbox.fail)
	}
	if _, retired := reg.RetiredVariables(created.ID)["my_app"]; retired {
		t.Fatal("uncommitted PatchRoot retired my_app before commit")
	}

	// A late commit failure on DetachRoot must also NOT retire $my_app.
	if _, err := reg.DetachRoot(ctx, created.ID, created.Roots[0].ID); !errors.Is(err, outbox.fail) {
		t.Fatalf("late-failing detach error = %v, want %v", err, outbox.fail)
	}
	if _, retired := reg.RetiredVariables(created.ID)["my_app"]; retired {
		t.Fatal("uncommitted DetachRoot retired my_app before commit")
	}
	outbox.fail = nil

	// Detach my.app without calling History.Record; next attach must still skip $my_app.
	_, err = reg.DetachRoot(ctx, created.ID, created.Roots[0].ID)
	testutil.FailErr(t, "detach my.app", err)
	if _, retired := reg.RetiredVariables(created.ID)["my_app"]; !retired {
		t.Fatal("committed DetachRoot did not retire my_app")
	}
	attached, err := reg.AttachRoot(ctx, created.ID, project.AttachRootParams{
		Path:  dir3,
		Label: "my_app",
	})
	testutil.FailErr(t, "attach my_app", err)
	if attached.Added.Variable != "my_app_2" {
		t.Fatalf("variable after un-kicked detach = %q; want my_app_2 (must not reuse retired my_app)", attached.Added.Variable)
	}

	// Promotion path: promoting a draft retires $draft atomically with commit.
	draft, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	dest := filepath.Join(t.TempDir(), "promoted-app")
	testutil.FailErr(t, "mkdir dest", os.MkdirAll(dest, 0o755))
	promoter := project.NewPromotionEngine(reg, nil)
	if _, err := promoter.Create(ctx, draft.ID, dest, false); err != nil {
		testutil.FailErr(t, "create promotion", err)
	}
	if _, err := promoter.Run(ctx, draft.ID); err != nil {
		testutil.FailErr(t, "run promotion", err)
	}
	// Attaching a new folder labelled "draft" after promotion must NOT reuse retired $draft.
	draftDir := t.TempDir()
	afterPromo, err := reg.AttachRoot(ctx, draft.ID, project.AttachRootParams{
		Path:  draftDir,
		Label: "draft",
	})
	testutil.FailErr(t, "attach draft-labelled root after promotion", err)
	if afterPromo.Added.Variable == "draft" {
		t.Fatalf("new attach after promotion reused retired $draft")
	}
	if afterPromo.Added.Variable != "draft_2" {
		t.Fatalf("variable after promotion = %q; want draft_2", afterPromo.Added.Variable)
	}
}

func runWithDeadline[T any](t *testing.T, label string, fn func() (T, error)) (T, error) {
	t.Helper()
	type result struct {
		val T
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := fn()
		done <- result{val: v, err: err}
	}()
	select {
	case res := <-done:
		return res.val, res.err
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not finish within 2s", label)
		var zero T
		return zero, nil
	}
}

func TestSQLRegistryReservedPrefixCollisionsDetachAndRename(t *testing.T) {
	prefixes := []string{"git", "lycaon", "ld", "dyld", "lc"}
	for _, prefix := range prefixes {
		t.Run(prefix+"/two_folders", func(t *testing.T) {
			ctx := t.Context()
			reg := projecttest.NewRegistry(t)
			created, err := runWithDeadline(t, "create colliding "+prefix+" roots", func() (*project.Project, error) {
				return reg.Create(ctx, project.CreateParams{
					Roots: []project.AttachRootParams{
						{Path: t.TempDir(), Label: prefix},
						{Path: t.TempDir(), Label: "." + prefix},
					},
				})
			})
			testutil.FailErr(t, "create colliding "+prefix+" roots", err)
			if created.Roots[0].Variable != prefix || created.Roots[1].Variable != "folder_"+prefix {
				t.Fatalf("initial variables for %s = %q, %q; want %q, %q", prefix, created.Roots[0].Variable, created.Roots[1].Variable, prefix, "folder_"+prefix)
			}

			third, err := runWithDeadline(t, "attach third "+prefix+" root", func() (*project.RootChange, error) {
				return reg.AttachRoot(ctx, created.ID, project.AttachRootParams{
					Path:  t.TempDir(),
					Label: prefix + "-",
				})
			})
			testutil.FailErr(t, "attach third "+prefix+" root", err)
			if third.Added.Variable != "folder_"+prefix+"_2" {
				t.Fatalf("third %s variable = %q, want %q", prefix, third.Added.Variable, "folder_"+prefix+"_2")
			}
		})

		t.Run(prefix+"/detach_and_reattach", func(t *testing.T) {
			ctx := t.Context()
			reg := projecttest.NewRegistry(t)
			created, err := reg.Create(ctx, project.CreateParams{
				Roots: []project.AttachRootParams{
					{Path: t.TempDir(), Label: prefix},
					{Path: t.TempDir(), Label: "keep"},
				},
			})
			testutil.FailErr(t, "create project for "+prefix, err)
			if created.Roots[0].Variable != prefix {
				t.Fatalf("initial %s variable = %q, want %q", prefix, created.Roots[0].Variable, prefix)
			}

			_, err = reg.DetachRoot(ctx, created.ID, created.Roots[0].ID)
			testutil.FailErr(t, "detach "+prefix, err)

			reattached, err := runWithDeadline(t, "reattach "+prefix, func() (*project.RootChange, error) {
				return reg.AttachRoot(ctx, created.ID, project.AttachRootParams{
					Path:  t.TempDir(),
					Label: prefix,
				})
			})
			testutil.FailErr(t, "reattach "+prefix, err)
			if reattached.Added.Variable != "folder_"+prefix {
				t.Fatalf("reattached %s variable = %q, want %q", prefix, reattached.Added.Variable, "folder_"+prefix)
			}
		})

		t.Run(prefix+"/rename", func(t *testing.T) {
			ctx := t.Context()
			reg := projecttest.NewRegistry(t)
			created, err := reg.Create(ctx, project.CreateParams{
				Roots: []project.AttachRootParams{
					{Path: t.TempDir(), Label: prefix},
					{Path: t.TempDir(), Label: "other"},
				},
			})
			testutil.FailErr(t, "create project for rename "+prefix, err)

			targetLabel := "." + prefix
			renamed, err := runWithDeadline(t, "rename to ."+prefix, func() (*project.RootChange, error) {
				return reg.PatchRoot(ctx, created.ID, created.Roots[1].ID, project.PatchRootParams{Label: &targetLabel})
			})
			testutil.FailErr(t, "rename to ."+prefix, err)
			var got string
			for _, r := range renamed.After.Roots {
				if r.ID == created.Roots[1].ID {
					got = r.Variable
				}
			}
			if got != "folder_"+prefix {
				t.Fatalf("renamed %s variable = %q, want %q", prefix, got, "folder_"+prefix)
			}
		})
	}
}
