package gitcmd

import (
	"context"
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
// repositories are not network sources.
func reportNetworkRead(ctx context.Context, admitted admittedRemotes, read networkRead) {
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

// placedPaths are the absolute paths of the files that an operation in the
// repository rooted at repoRoot may have filled, even if it failed later.
func placedPaths(repoRoot string, res git.OperationResult) []string {
	if !res.Attempted {
		return nil
	}
	out := make([]string, 0, len(res.Paths))
	for _, p := range res.Paths {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, filepath.Join(repoRoot, filepath.FromSlash(p)))
		}
	}
	return out
}

// objectWriters place committed content from the object store in the work
// tree.
var objectWriters = map[string]bool{
	"git merge": true, "git rebase": true, "git cherry-pick": true, "git revert": true, "git checkout": true,
	"git switch": true, "git restore": true, "git reset": true, "git stash": true,
}

type placedFilesKey struct{}

// followObjects tells the program's provenance that the command reads the
// repository's object store, which a network transfer may have filled. A
// command that places files from the store then reports them with
// reportPlacedFiles.
func followObjects(ctx context.Context, command, dir string) (context.Context, error) {
	repo, ok := gitrepo.Discover(dir)
	if !ok || repo.CommonDir == "" {
		return ctx, nil
	}
	evidence.ReportContentRead(ctx, repo.CommonDir)
	if !objectWriters[command] {
		return ctx, nil
	}
	recordOrigins, err := evidence.BeginFileChanges(ctx)
	if err != nil {
		return nil, err
	}
	return context.WithValue(ctx, placedFilesKey{}, func(res git.OperationResult) {
		for _, file := range placedPaths(repo.Root, res) {
			recordOrigins(evidence.FileChange{Kind: evidence.FileJoined, Path: file, From: []string{repo.CommonDir}})
		}
	}), nil
}

// reportPlacedFiles records the work-tree files an operation filled.
func reportPlacedFiles(ctx context.Context, res git.OperationResult) {
	if report, ok := ctx.Value(placedFilesKey{}).(func(git.OperationResult)); ok {
		report(res)
	}
}
