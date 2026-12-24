package gitcmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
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

	if paths := mergedPaths("/work/repo", []string{"src/a.go", " ", "README.md"}); !slices.Equal(paths, []string{filepath.Join("/work/repo", "src", "a.go"), filepath.Join("/work/repo", "README.md")}) {
		t.Fatalf("merged paths = %v", paths)
	}
}

type followedObjects struct {
	begun []evidence.FileDerivation
	made  []evidence.DerivedFile
	err   error
}

func (f *followedObjects) BeginDerivation(d evidence.FileDerivation) (func(...evidence.DerivedFile), error) {
	f.begun = append(f.begun, d)
	return func(made ...evidence.DerivedFile) { f.made = append(f.made, made...) }, f.err
}

func (*followedObjects) BeginTransfer(evidence.FileTransfer) (func(...evidence.FileTransfer), error) {
	return nil, errors.New("not a transfer")
}

// A Git command reports its repository's object store as what it reads. One
// that fills the work tree from the store asks for the store's origin first and
// reports those files as derived from it; other commands report none.
func TestGitCommandsReportTheirObjectStore(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve temp root", err)
	for _, dir := range []string{".git/objects", ".git/refs", "sub"} {
		testutil.FailErr(t, "create object-store dirs", os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	store := filepath.Join(root, ".git")
	var reads []string
	follower := &followedObjects{}
	base := evidence.WithContentReadObserver(t.Context(), func(path string) { reads = append(reads, path) })
	base = evidence.WithFileOriginFollower(base, follower)

	ctx, err := followObjects(base, "git add", filepath.Join(root, "sub"))
	testutil.FailErr(t, "follow git add", err)
	reportPlacedFiles(ctx, []string{"src/b.go"})
	if !slices.Equal(reads, []string{store}) || len(follower.begun) != 0 || len(follower.made) != 0 {
		t.Fatalf("git add read %v, derived %+v from %+v", reads, follower.made, follower.begun)
	}
	ctx, err = followObjects(base, "git merge", filepath.Join(root, "sub"))
	testutil.FailErr(t, "follow git merge", err)
	reportPlacedFiles(ctx, []string{"src/a.go"})
	if len(follower.begun) != 1 || !slices.Equal(follower.begun[0].Sources, []string{store}) || follower.begun[0].Rewrites ||
		!slices.Equal(follower.made, []evidence.DerivedFile{{Path: filepath.Join(root, "src", "a.go")}}) {
		t.Fatalf("git merge derived %+v from %+v", follower.made, follower.begun)
	}
	follower.err = errors.New("origins cannot be read")
	if _, err := followObjects(base, "git merge", root); !errors.Is(err, follower.err) {
		t.Fatalf("git merge goes on without the store's origin: %v", err)
	}
}
