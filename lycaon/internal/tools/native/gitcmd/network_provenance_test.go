package gitcmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A Git transfer reports its network remotes without credentials, and only
// those: local and loopback repositories are not network sources.
func TestNetworkReadsReportTheirRemotes(t *testing.T) {
	var got []evidence.ExchangeProvenance
	ctx := evidence.WithExchangeProvenanceObserver(context.Background(), func(p evidence.ExchangeProvenance) { got = append(got, p) })
	admitted := admittedRemotes{urls: []string{
		"https://user:token@git.example.test/org/repo.git?x=1#frag",
		"git@ssh.example.test:org/repo.git",
		"/srv/local/repo.git",
		"http://127.0.0.1:9418/repo.git",
	}}
	reportNetworkRead(ctx, admitted, networkRead{wroteStderr: true, trees: []string{"/work/repo"}})
	want := []string{"https://git.example.test/org/repo.git", "ssh://ssh.example.test/org/repo.git"}
	if len(got) != 1 || !got[0].External || !slices.Equal(got[0].ObservedURLs, want) || !got[0].WroteStderr || got[0].WroteStdout || !slices.Equal(got[0].WrittenTrees, []string{"/work/repo"}) {
		t.Fatalf("reported %+v, want remotes %v", got, want)
	}

	got = nil
	reportNetworkRead(ctx, admittedRemotes{urls: []string{"/srv/local/repo.git", "http://localhost:8080/r.git"}}, networkRead{wroteStdout: true})
	if len(got) != 0 {
		t.Fatalf("local transfer reported as a network read: %+v", got)
	}
}

// A Git command reports its repository's object store as what it reads, the
// files it changed from the store, and the files whose content it stored. One
// that moves content makes sure first that origins can be read.
func TestGitCommandsReportWhatTheyMoveBetweenStoreAndFiles(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve temp root", err)
	for _, dir := range []string{".git/objects", ".git/refs", "sub"} {
		testutil.FailErr(t, "create object-store dirs", os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	for _, name := range []string{"done.go", "partial.go"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), nil, 0o644))
	}
	store := filepath.Join(root, ".git")
	var reads []string
	var changes []evidence.FileChange
	var unreadable error
	base := evidence.WithContentReadObserver(t.Context(), func(path string) { reads = append(reads, path) })
	base = evidence.WithFileChangeObserver(base, func(...evidence.FileChange) (func(...evidence.FileChange), error) {
		return func(made ...evidence.FileChange) { changes = append(changes, made...) }, unreadable
	})
	result := git.OperationResult{Attempted: true, Changed: []git.ChangedFile{{Path: "done.go", Reviewed: true}, {Path: "partial.go"}, {Path: "gone.go", Reviewed: true, Removed: true}}}
	for command, want := range map[string]struct {
		finished evidence.FileChangeKind
		stores   bool
	}{
		"git restore": {evidence.FileWritten, false},
		"git merge":   {evidence.FileJoined, false},
		"git stash":   {evidence.FileJoined, true},
	} {
		reads, changes = nil, nil
		ctx, err := followObjects(base, command, filepath.Join(root, "sub"))
		testutil.FailErr(t, "follow "+command, err)
		reportPlacedFiles(ctx, result)
		expected := []evidence.FileChange{
			{Kind: want.finished, Path: filepath.Join(root, "done.go"), From: []string{store}},
			{Kind: evidence.FileJoined, Path: filepath.Join(root, "partial.go"), From: []string{store}},
			{Kind: evidence.FileRemoved, Path: filepath.Join(root, "gone.go")},
		}
		if want.stores {
			reportStoredFiles(ctx, []string{"done.go"})
			expected = append(expected, evidence.FileChange{Kind: evidence.FileJoined, Path: store, From: []string{filepath.Join(root, "done.go")}, Folder: true})
		}
		if !slices.Equal(reads, []string{store}) || !reflect.DeepEqual(changes, expected) {
			t.Errorf("%s read %v and changed %+v, want %+v", command, reads, changes, expected)
		}
	}
	reads, changes = nil, nil
	ctx, err := followObjects(base, "git log", root)
	testutil.FailErr(t, "follow git log", err)
	reportPlacedFiles(ctx, result)
	if !slices.Equal(reads, []string{store}) || len(changes) != 0 {
		t.Errorf("git log read %v and changed %+v", reads, changes)
	}
	unreadable = errors.New("origins cannot be read")
	if _, err := followObjects(base, "git merge", root); !errors.Is(err, unreadable) {
		t.Fatalf("git merge goes on without the store's origin: %v", err)
	}
}

// A folder whose Git pointer leads nowhere stops the commands that read its
// repository, and not those that make another one.
func TestABrokenRepositoryStopsOnlyWhatReadsIt(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "write pointer", os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: nowhere\n"), 0o644))
	for _, forms := range []map[string]operandRule{readForms, mutateForms} {
		for name := range forms {
			_, err := followObjects(t.Context(), name, dir)
			if stopped, makes := err != nil, name == "git clone" || name == "git init"; stopped == makes {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}
