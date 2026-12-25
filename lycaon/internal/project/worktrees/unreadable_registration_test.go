package worktrees_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// storedCheckout is a checkout with a record and a chat, and what happened to it
// since the record was written.
type storedCheckout struct {
	name string
	// change happens after the record was written.
	change func(t *testing.T, sqlDB *db.Store, primary, folder string)
	// now is where the checkout lies after the change; empty if it is gone.
	now string
	// used is the folder a command works in; empty if none is left.
	used string
	// replaced: once its registration is read, this record gives way to another.
	replaced bool
}

func storedCheckouts() []storedCheckout {
	forgetEvidence := func(t *testing.T, sqlDB *db.Store, _, folder string) {
		_, err := sqlDB.ExecContext(t.Context(), `UPDATE source_worktrees SET common_dir='', admin_dir='', common_identity='', admin_identity='', worktree_identity='' WHERE worktree_path=?`, folder)
		testutil.FailErr(t, "forget the registration evidence", err)
	}
	remove := func(t *testing.T, folder string) { testutil.FailErr(t, "remove the folder", os.RemoveAll(folder)) }
	return []storedCheckout{
		{name: "in place", change: func(*testing.T, *db.Store, string, string) {}, now: "side", used: "side"},
		{name: "folder gone", now: "side", change: func(t *testing.T, _ *db.Store, _, folder string) { remove(t, folder) }},
		{name: "moved", now: "elsewhere", used: "elsewhere", change: func(t *testing.T, _ *db.Store, primary, folder string) {
			runGitCmd(t, primary, "worktree", "move", folder, filepath.Join(filepath.Dir(folder), "elsewhere"))
		}},
		{name: "moved, another in its place", now: "elsewhere", used: "side", change: func(t *testing.T, _ *db.Store, primary, folder string) {
			runGitCmd(t, primary, "worktree", "move", folder, filepath.Join(filepath.Dir(folder), "elsewhere"))
			runGitCmd(t, primary, "worktree", "add", "-q", "-b", "another", folder)
		}},
		{name: "recorded without evidence", change: forgetEvidence, now: "side", used: "side"},
		{name: "recorded without evidence, folder gone", replaced: true, change: func(t *testing.T, sqlDB *db.Store, primary, folder string) {
			forgetEvidence(t, sqlDB, primary, folder)
			remove(t, folder)
		}},
	}
}

// Whichever entry of a registration cannot be read, neither a refresh nor a use
// retires a stored checkout or takes it from its chat, and no use is dropped
// without an error. Once everything can be read, the record is where the
// checkout is.
func TestAnUnreadableRegistrationCostsNoCheckout(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("permissions do not bind this user")
	}
	// Git names the folder of a registration after the checkout it was made for.
	entries := []string{
		"primary/.git", "primary/.git/config", "primary/.git/HEAD", "primary/.git/worktrees",
		"primary/.git/worktrees/side", "primary/.git/worktrees/side/HEAD",
		"primary/.git/worktrees/side/commondir", "primary/.git/worktrees/side/gitdir",
		"side", "side/.git", "elsewhere", "elsewhere/.git",
	}
	// Closed, open only to those who know the names, open only to listing.
	modes := []fs.FileMode{0, 0o300, 0o400}
	for _, state := range storedCheckouts() {
		for _, entry := range entries {
			for _, mode := range modes {
				if state.replaced && mode != 0 {
					continue // Partly open entries can be read here.
				}
				t.Run(fmt.Sprintf("%s/%s/%o", state.name, entry, mode), func(t *testing.T) {
					t.Parallel()
					unreadableEntryKeepsCheckout(t, state, entry, mode)
				})
			}
		}
	}
}

func unreadableEntryKeepsCheckout(t *testing.T, state storedCheckout, entry string, mode fs.FileMode) {
	base, primary := initGitFixture(t)
	folder := filepath.Join(base, "side")
	runGitCmd(t, primary, "worktree", "add", "-q", "-b", "side", folder)
	sqlDB := openInventoryStore(t, primary)
	seedActorSessions(t, sqlDB, "chat")
	spec := worktrees.RepoSpec{ProjectID: testdbseed.DefaultProjectID, RepoID: git.DeriveRepoID(primary), Toplevel: primary}
	inv := worktrees.New(sqlDB, worktrees.Options{})
	items, err := inv.Read(t.Context(), spec)
	testutil.FailErr(t, "first read", err)
	stored, ok := findCheckoutByPath(items, folder)
	if !ok {
		t.Fatal("missing checkout")
	}
	sessions := store.NewSQL(sqlDB).Sessions
	testutil.FailErr(t, "bind the chat", sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID: "chat", ProjectID: spec.ProjectID, RepoID: spec.RepoID, Toplevel: primary, WorktreePath: folder, Branch: "side",
	}))
	state.change(t, sqlDB, primary, folder)

	path := filepath.Join(base, entry)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir() && mode != 0) {
		return // No such entry in this state, or a file, which is readable or not.
	}
	testutil.FailErr(t, "stat the entry", err)
	kept := func(when string) {
		t.Helper()
		binding, bound, err := sessions.GetWorktreeBinding(t.Context(), "chat")
		testutil.FailErr(t, "read the binding", err)
		if !bound || binding.WorktreeID != stored.ID || binding.State != string(worktrees.CheckoutActive) {
			t.Errorf("%s the chat has %+v, want %s", when, binding, stored.ID)
		}
	}
	func() {
		testutil.FailErr(t, "take the permissions", os.Chmod(path, mode))
		defer func() { testutil.FailErr(t, "give the permissions back", os.Chmod(path, info.Mode().Perm())) }()
		// A refresh may fail; it must not decide.
		_, _ = inv.Refresh(t.Context(), spec)
		kept("after a refresh")
		if state.used == "" {
			return
		}
		out, err := inv.RecordUsage(t.Context(), worktrees.UsageInput{
			ProjectID: spec.ProjectID, RootSessionID: "chat", ActivityID: "use",
			TargetPath: filepath.Join(base, state.used, "packages", "a", "app.go"),
		})
		if !out.Recorded && err == nil {
			t.Error("the use was dropped without an error")
		}
		kept("after a use")
	}()
	if state.replaced {
		return
	}
	items, err = inv.Refresh(t.Context(), spec)
	testutil.FailErr(t, "refresh with everything readable", err)
	kept("with everything readable")
	if now, ok := findCheckoutByPath(items, filepath.Join(base, state.now)); !ok || now.ID != stored.ID {
		t.Errorf("the checkout at %s is %+v, want %s", state.now, now, stored.ID)
	}
}
