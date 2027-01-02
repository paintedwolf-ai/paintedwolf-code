package sourceledger

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A Git change that names its files records each one it changed, also a file the
// history did not know, and credits the call that made the change.
func TestGitMutationRecordsEachExactFile(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	store.Git.SetGitReader(&fakeGitReader{states: map[string]gitstate.State{root: {Repo: gitstate.RepoPresent, HeadCommit: "one"}}})
	at := func(path string) string { return filepath.Join(root, filepath.FromSlash(path)) }
	remove := func(path string) { testutil.FailErr(t, "remove "+path, os.Remove(at(path))) }
	link := func(target, path string) { testutil.FailErr(t, "link "+path, os.Symlink(target, at(path))) }
	change := func(call string, paths gitstate.MutationPaths, effect func()) map[string][]api.SourceChangeOp {
		t.Helper()
		invocation := store.Git.GitMutationContext(ctx, "p1", onDiskRoots(root), Contributor{
			Origin: api.SourceChangeOriginAgent, SessionID: "s1", Turn: 1, ToolCallID: call, ToolName: "git_restore",
		})
		finish, err := gitstate.BeginMutation(invocation, root, paths)
		testutil.FailErr(t, "begin "+call, err)
		effect()
		testutil.FailErr(t, "finish "+call, finish(ctx))
		walk, err := store.Walk.QueryWalk(ctx, "p1", Baseline{Kind: BaselineTurn, SessionID: "s1", Turn: 1}, 100, 0, CommitLens{})
		testutil.FailErr(t, "read history", err)
		var effects []Effect
		for _, file := range walk.Files {
			for _, effect := range file.Effects {
				if effect.ToolCallID == call {
					effects = append(effects, effect)
				}
			}
		}
		slices.SortFunc(effects, func(a, b Effect) int { return int(a.Ordinal - b.Ordinal) })
		ops := map[string][]api.SourceChangeOp{}
		for _, effect := range effects {
			ops[effect.Path] = append(ops[effect.Path], effect.Op)
		}
		return ops
	}
	check := func(call string, got, want map[string][]api.SourceChangeOp) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s recorded %v, want %v", call, got, want)
		}
	}
	const created, written, deleted = api.SourceChangeOpCreate, api.SourceChangeOpWrite, api.SourceChangeOpDelete

	trackRootFile(t, store, ctx, root, "known.txt", "known")
	trackRootFile(t, store, ctx, root, "known-to-link.txt", "known")
	for _, path := range []string{"edited.txt", "removed.txt", "same.txt", "unnamed.txt", "sub", "file-to-link.txt"} {
		writeRootFile(t, root, path, "before")
	}
	link("same.txt", "link")
	link("same.txt", "link-to-file")
	paths := gitstate.MutationPaths{Exact: []string{
		"edited.txt", "file-to-link.txt", "known-to-link.txt", "known.txt", "link", "link-to-file", "removed.txt", "same.txt", "sub", "sub/deep/new.txt",
	}}
	check("restore", change("restore", paths, func() {
		writeRootFile(t, root, "known.txt", "after")
		writeRootFile(t, root, "edited.txt", "after")
		writeRootFile(t, root, "unnamed.txt", "after")
		remove("removed.txt")
		remove("sub")
		writeRootFile(t, root, "sub/deep/new.txt", "after")
		remove("link")
		link("known.txt", "link")
		remove("link-to-file")
		writeRootFile(t, root, "link-to-file", "after")
		remove("file-to-link.txt")
		link("same.txt", "file-to-link.txt")
		remove("known-to-link.txt")
		link("same.txt", "known-to-link.txt")
	}), map[string][]api.SourceChangeOp{
		"known.txt": {written}, "edited.txt": {written}, "removed.txt": {deleted}, "sub": {deleted}, "sub/deep/new.txt": {created},
		"link": {written}, "link-to-file": {deleted, created}, "file-to-link.txt": {deleted, created}, "known-to-link.txt": {deleted, created},
	})

	// The links now have a history of their own.
	paths = gitstate.MutationPaths{Exact: []string{"file-to-link.txt", "known-to-link.txt", "link"}}
	check("again", change("again", paths, func() {
		remove("link")
		remove("known-to-link.txt")
		writeRootFile(t, root, "known-to-link.txt", "known")
	}), map[string][]api.SourceChangeOp{"link": {deleted}, "known-to-link.txt": {deleted, created}})
}
