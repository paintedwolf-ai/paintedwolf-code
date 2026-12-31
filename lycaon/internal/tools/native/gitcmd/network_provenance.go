package gitcmd

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// networkRead is what one Git transfer brought in from its network remotes.
type networkRead struct {
	wroteStdout, wroteStderr bool
	// files and trees are the workspace paths the transfer filled.
	files, trees []string
}

// reportNetworkRead tells the program's provenance what a transfer from the
// admitted remotes delivered: ref names and remote messages in its output,
// and repository content in the files or tree it filled. Local and loopback
// repositories are not network sources, but what a local one holds may have come
// from outside before.
func reportNetworkRead(ctx context.Context, admitted admittedRemotes, read networkRead) {
	if len(admitted.stores) > 0 {
		for _, tree := range read.trees {
			admitted.recordOrigins(evidence.FileChange{Kind: evidence.FileJoined, Path: tree, From: admitted.stores, Folder: true})
		}
	}
	var urls []string
	for _, raw := range admitted.urls {
		if u := provenanceURL(raw); u != "" {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return
	}
	evidence.ReportExchangeProvenance(ctx, evidence.ExchangeProvenance{
		External: true, ObservedURLs: urls,
		WroteStdout: read.wroteStdout, WroteStderr: read.wroteStderr,
		JoinedFiles: read.files, WrittenTrees: read.trees,
	})
}

// provenanceURL names a network remote without credentials, query or fragment.
func provenanceURL(raw string) string {
	host := remoteNetworkHost(raw)
	if host == "" || egress.SyntacticLoopback(host) {
		return ""
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		u.User, u.RawQuery, u.Fragment = nil, "", ""
		return u.String()
	}
	// scp-like syntax: [user@]host:path
	_, repoPath, _ := strings.Cut(raw, ":")
	return (&url.URL{Scheme: "ssh", Host: host, Path: "/" + strings.TrimPrefix(repoPath, "/")}).String()
}

// objectWriters change files of the work tree, and what they make of a file that
// they finish. A merge keeps lines of the file it
// changes; the others take the whole file from the store.
var objectWriters = map[string]evidence.FileChangeKind{
	"git merge": evidence.FileJoined, "git rebase": evidence.FileJoined, "git cherry-pick": evidence.FileJoined,
	"git revert": evidence.FileJoined, "git stash": evidence.FileJoined, "git pull": evidence.FileJoined,
	"git commit":   evidence.FileJoined, // it goes on with a stopped merge or rebase
	"git checkout": evidence.FileWritten, "git switch": evidence.FileWritten, "git restore": evidence.FileWritten,
	"git reset": evidence.FileWritten, "git worktree": evidence.FileWritten,
	"git bisect": evidence.FileWritten, "git bisect start": evidence.FileWritten, "git bisect skip": evidence.FileWritten,
	"git bisect run": evidence.FileWritten, "git bisect reset": evidence.FileWritten,
	"git clean": evidence.FileRemoved,
}

// objectStorers put the content of files in the object store. The store does not
// say which object came from which file, so whatever is read from it later has
// the origins of all of them.
var objectStorers = map[string]bool{"git add": true, "git commit": true, "git stash": true, "git apply": true}

type objectFlowKey struct{}

// objectFlow is what a command moves between the work tree at root and the
// object store, which all work trees of a repository share.
type objectFlow struct {
	root, store string
	filled      evidence.FileChangeKind
	record      func(...evidence.FileChange)
}

// repositoryMakers create a repository and read none from the current folder.
var repositoryMakers = map[string]bool{"git clone": true, "git init": true}

// followObjects tells the program's provenance that the command reads the
// repository's object store. A command that also moves content between the store
// and files reports it with reportPlacedFiles and reportStoredFiles.
func followObjects(ctx context.Context, command, dir string) (context.Context, error) {
	if repositoryMakers[command] {
		return ctx, nil
	}
	repo, err := gitrepo.Discover(dir)
	if errors.Is(err, gitrepo.ErrNotRepository) {
		return ctx, nil
	}
	if err != nil {
		return ctx, err
	}
	if repo.CommonDir == "" {
		return ctx, nil
	}
	if filled, writes := objectWriters[command]; writes || objectStorers[command] {
		record, err := evidence.BeginFileChanges(ctx)
		if err != nil {
			return nil, err
		}
		ctx = context.WithValue(ctx, objectFlowKey{}, objectFlow{root: repo.Root, store: repo.CommonDir, filled: filled, record: record})
	}
	evidence.ReportContentRead(ctx, repo.CommonDir)
	return ctx, nil
}

// reportPlacedFiles records the work-tree files an operation changed, even if it
// failed. A file it did not finish may hold old content beside the new.
func reportPlacedFiles(ctx context.Context, res git.OperationResult) {
	flow, ok := ctx.Value(objectFlowKey{}).(objectFlow)
	if !ok {
		return
	}
	for _, file := range res.Changed {
		change := evidence.FileChange{Kind: flow.filled, Path: filepath.Join(flow.root, filepath.FromSlash(file.Path)), From: []string{flow.store}}
		if file.Removed {
			change = evidence.FileChange{Kind: evidence.FileRemoved, Path: change.Path}
		} else if !file.Reviewed {
			change.Kind = evidence.FileJoined
		}
		flow.record(change)
	}
}

// reportPlacedTree records a new work tree filled from the store.
func reportPlacedTree(ctx context.Context, dir string) {
	if flow, ok := ctx.Value(objectFlowKey{}).(objectFlow); ok {
		flow.record(evidence.FileChange{Kind: flow.filled, Path: dir, From: []string{flow.store}, Folder: true})
	}
}

// reportStoredFiles records that the store may hold the content of files, named
// from the root of the work tree.
func reportStoredFiles(ctx context.Context, files []string) {
	flow, ok := ctx.Value(objectFlowKey{}).(objectFlow)
	if !ok || len(files) == 0 {
		return
	}
	change := evidence.FileChange{Kind: evidence.FileJoined, Path: flow.store, Folder: true}
	for _, file := range files {
		change.From = append(change.From, filepath.Join(flow.root, filepath.FromSlash(file)))
	}
	flow.record(change)
}
