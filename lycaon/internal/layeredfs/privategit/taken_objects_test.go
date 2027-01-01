package privategit

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// gitFolderSource gives what the .git of the repository dir has now as a mounted view's changes in own.
// opened gets the names that are read.
func gitFolderSource(t *testing.T, dir string, opened *[]string) MadeSource {
	t.Helper()
	source := MadeSource{Open: func(entry layeredfs.ChangeEntry) (io.ReadCloser, error) {
		name := strings.TrimPrefix(entry.Path.Rel, "own/")
		*opened = append(*opened, name)
		return os.Open(filepath.Join(dir, name))
	}}
	testutil.FailErr(t, "list repository", filepath.WalkDir(filepath.Join(dir, ".git"), func(name string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		source.Held = append(source.Held, layeredfs.ChangeEntry{
			Kind: layeredfs.EntryRegular, Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "own/" + filepath.ToSlash(rel)},
			Final: layeredfs.ChangeFinalAttr{Size: info.Size(), ModTime: info.ModTime()},
		})
		return nil
	}))
	return source
}

func objectFiles(source MadeSource) []string {
	var names []string
	for _, entry := range source.Held {
		if name := strings.TrimPrefix(entry.Path.Rel, "own/"); isObjectFile(strings.TrimPrefix(name, ".git/")) {
			names = append(names, name)
		}
	}
	return names
}

// Writes wait during the hold, so it reads no object file again that was copied before. Whatever Git does
// to the repository in between, the checkpoint has all of it or says that it has not.
func TestTheHoldReadsOnlyObjectFilesThatAreNew(t *testing.T) {
	commit := func(t *testing.T, dir, name string) {
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644))
		gittest.CommitAll(t, dir, name)
	}
	for name, tc := range map[string]struct {
		between func(t *testing.T, dir string)
		unsaved UnsavedReason
	}{
		"nothing happens": {between: func(*testing.T, string) {}},
		"a commit":        {between: func(t *testing.T, dir string) { commit(t, dir, "second") }},
		"a repack": {between: func(t *testing.T, dir string) {
			commit(t, dir, "second")
			gittest.Run(t, dir, "repack", "-adq")
			gittest.Run(t, dir, "multi-pack-index", "write")
		}},
		"an object is lost": {between: func(t *testing.T, dir string) {
			blob := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD:file"))
			testutil.FailErr(t, "remove object", os.Remove(filepath.Join(dir, ".git", "objects", blob[:2], blob[2:])))
		}, unsaved: UnsavedUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHostileRepo(t)
			dir := t.TempDir()
			gittest.Init(t, dir)
			commit(t, dir, "file")
			var before, during []string
			first := gitFolderSource(t, dir, &before)
			taken, err := h.mgr.TakeObjects(t.Context(), h.viewID, first)
			testutil.FailErr(t, "copy the objects", err)
			defer taken.Close()
			for _, file := range objectFiles(first) {
				if !slices.Contains(before, file) {
					t.Errorf("%s was not copied before the hold", file)
				}
			}

			tc.between(t, dir)
			source := gitFolderSource(t, dir, &during)
			source.Taken = taken
			made, err := h.mgr.MadeRepositories(t.Context(), h.viewID, source, false)
			testutil.FailErr(t, "read the repository", err)
			if len(made) != 1 {
				t.Fatalf("found %d repositories", len(made))
			}
			defer made[0].Close()
			var added []string
			for _, file := range objectFiles(source) {
				if !slices.Contains(objectFiles(first), file) {
					added = append(added, file)
				}
			}
			read := slices.DeleteFunc(during, func(file string) bool { return !isObjectFile(strings.TrimPrefix(file, ".git/")) })
			slices.Sort(read)
			slices.Sort(added)
			if !slices.Equal(read, added) {
				t.Errorf("the hold read %v, new are %v", read, added)
			}

			kept, err := made[0].Retain(t.Context(), h.mgr, "checkpoint")
			testutil.FailErr(t, "keep the repository", err)
			if made[0].Unsaved != tc.unsaved {
				t.Fatalf("unsaved: %q, want %q", made[0].Unsaved, tc.unsaved)
			}
			if tc.unsaved != "" {
				return
			}
			for line := range strings.Lines(gittest.Run(t, dir, "rev-list", "--objects", "--all")) {
				if oid := strings.Fields(line)[0]; !slices.Contains(kept, oid) {
					t.Errorf("object %s is not kept", oid)
				}
			}
		})
	}
}

// A file that was still being written when it was copied is read again.
func TestTheHoldReadsAFileAgainThatWasWrittenTo(t *testing.T) {
	h := newHostileRepo(t)
	dir := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "file"), []byte("own\n"), 0o644))
	gittest.InitCommit(t, dir, "own")
	blob := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD:file"))
	object := filepath.Join(dir, ".git", "objects", blob[:2], blob[2:])
	whole, err := os.ReadFile(object)
	testutil.FailErr(t, "read object", err)
	testutil.FailErr(t, "open object", os.Chmod(object, 0o644))
	testutil.FailErr(t, "cut object", os.WriteFile(object, whole[:len(whole)/2], 0o644))
	var opened []string
	taken, err := h.mgr.TakeObjects(t.Context(), h.viewID, gitFolderSource(t, dir, &opened))
	testutil.FailErr(t, "copy the objects", err)
	defer taken.Close()
	testutil.FailErr(t, "finish object", os.WriteFile(object, whole, 0o644))
	source := gitFolderSource(t, dir, &opened)
	source.Taken = taken
	made, err := h.mgr.MadeRepositories(t.Context(), h.viewID, source, false)
	testutil.FailErr(t, "read the repository", err)
	if len(made) != 1 {
		t.Fatalf("found %d repositories", len(made))
	}
	defer made[0].Close()
	kept, err := made[0].Retain(t.Context(), h.mgr, "checkpoint")
	testutil.FailErr(t, "keep the repository", err)
	if !slices.Contains(kept, blob) {
		t.Fatalf("the file is not kept: %v, unsaved %q", kept, made[0].Unsaved)
	}
}
