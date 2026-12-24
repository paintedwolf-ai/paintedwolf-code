package git

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// fetchHead lists what the last fetch brought.
const fetchHead = "FETCH_HEAD"

// fetchedCommit is the commit the last fetch named for merging. Without an
// upstream a fetch still lists every branch it brought, and none of those is one.
func fetchedCommit(dir string) (string, error) {
	repo, ok := gitrepo.Discover(dir)
	if !ok {
		return "", ErrNotRepository
	}
	raw, err := os.ReadFile(filepath.Join(repo.GitDir, fetchHead))
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	found := ""
	for line := range strings.Lines(string(raw)) {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 || fields[1] == "not-for-merge" || !validObjectID(fields[0]) {
			continue
		}
		if found != "" {
			return "", operationRefusal("several_fetched_branches")
		}
		found = fields[0]
	}
	if found == "" {
		return "", operationRefusal("fetch_head_missing")
	}
	return found, nil
}

// affectedPaths names every file the planned operation can change: the local
// changes it takes out of the tree, and what differs in each commit it goes to.
func (p *preparedOperation) affectedPaths(ctx context.Context, dir string) ([]string, error) {
	r := p.request
	if r.Kind == "stash" {
		switch r.Action {
		case "apply":
			return p.stashPaths(ctx, dir)
		case "drop":
			return []string{}, nil
		}
	}
	local, err := p.localChanges()
	if err != nil {
		return nil, err
	}
	paths := []string{}
	for _, entry := range local {
		if p.takesOut(entry) {
			paths = append(paths, entry.path)
			if from := renameSource(entry); from != "" {
				paths = append(paths, from)
			}
		}
	}
	for _, oid := range p.refs {
		if oid == "" || oid == p.result.Before.Head || p.result.Before.Head == "" {
			continue
		}
		collect := func(raw []byte) error {
			if len(raw) == 0 {
				return nil
			}
			path, err := parseRepoPath(raw)
			if err == nil {
				paths = append(paths, path)
			}
			return err
		}
		args := []string{"diff", "--name-only", "--no-renames", "-z", p.result.Before.Head, oid, "--"}
		if err := gitexec.RunRecords(ctx, dir, args, hermeticOpts(0), collect); err != nil {
			return nil, err
		}
	}
	return uniquePaths(paths), nil
}

// takesOut reports a local change the operation removes from the tree. Git
// refuses the other operations rather than let them replace such a file.
func (p *preparedOperation) takesOut(entry porcelainEntry) bool {
	r := p.request
	untracked := entry.status == "??"
	switch r.Kind {
	case "reset":
		return (r.Mode == "hard" || r.Mode == "merge" || r.Mode == "keep") && (!untracked || r.IncludeUntracked)
	case "clean":
		return untracked && inRequestedScope(r.Paths, entry.path)
	case "stash":
		return (!untracked || r.IncludeUntracked) && inRequestedScope(r.Paths, entry.path)
	case "checkout":
		return !untracked && r.Action == "paths" && inRequestedScope(r.Paths, entry.path)
	case "merge", "cherry-pick", "revert", "rebase":
		return !untracked && r.continuing()
	}
	return false
}

func inRequestedScope(scope []string, path string) bool {
	return len(scope) == 0 || slices.ContainsFunc(scope, func(requested string) bool {
		requested = filepath.ToSlash(filepath.Clean(requested))
		return requested == "." || path == requested || strings.HasPrefix(path, requested+"/")
	})
}

// localChanges lists the files that differ from HEAD, untracked ones included.
func (p *preparedOperation) localChanges() ([]porcelainEntry, error) {
	var parser porcelainParser
	for _, record := range bytes.Split([]byte(p.status), []byte{0}) {
		if len(record) == 0 {
			continue
		}
		if err := parser.record(record); err != nil {
			return nil, err
		}
	}
	_, entries, err := parser.finish()
	return entries, err
}

// unsavedPaths are the files this operation changes whose present text no
// commit holds.
func (p *preparedOperation) unsavedPaths() ([]string, error) {
	if len(p.result.Paths) == 0 || p.request.indexOnly() {
		return nil, nil
	}
	local, err := p.localChanges()
	if err != nil {
		return nil, err
	}
	changed := make(map[string]bool, len(p.result.Paths))
	for _, path := range p.result.Paths {
		changed[path] = true
	}
	unsaved := []string{}
	for _, entry := range local {
		if changed[entry.path] {
			unsaved = append(unsaved, entry.path)
		}
	}
	return unsaved, nil
}

// markUnsaved names the reviewed files whose present text Git keeps nowhere. A
// stash holds the text of the changes it takes away.
func (p *preparedOperation) markUnsaved() error {
	if p.request.Kind == "stash" {
		return nil
	}
	unsaved, err := p.unsavedPaths()
	if err != nil {
		return err
	}
	keptNowhere := make(map[string]bool, len(unsaved))
	for _, path := range unsaved {
		keptNowhere[path] = true
	}
	for i := range p.files {
		p.files[i].Unsaved = keptNowhere[p.files[i].Path]
	}
	return nil
}
