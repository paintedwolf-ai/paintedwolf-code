package git

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
)

// fetchHead lists what the last fetch brought.
const fetchHead = "FETCH_HEAD"

// fetchedCommit is the commit the last fetch named for merging, or the only one
// it brought. Without an upstream a fetch lists its branches and names none, so
// several of them leave no commit to choose.
func fetchedCommit(dir string) (string, error) {
	repo, ok := gitrepo.Discover(dir)
	if !ok {
		return "", ErrNotRepository
	}
	raw, err := os.ReadFile(filepath.Join(repo.GitDir, fetchHead))
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	var named, brought []string
	for line := range strings.Lines(string(raw)) {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 || !validObjectID(fields[0]) {
			continue
		}
		brought = append(brought, fields[0])
		if fields[1] != "not-for-merge" {
			named = append(named, fields[0])
		}
	}
	if len(named) == 0 {
		named = brought
	}
	switch len(named) {
	case 0:
		return "", operationRefusal("fetch_head_missing")
	case 1:
		return named[0], nil
	default:
		return "", operationRefusal("several_fetched_branches")
	}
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
	local, err := gitstate.ParseStatus([]byte(p.status))
	if err != nil {
		return nil, err
	}
	paths := []string{}
	for _, change := range local.Changes {
		if p.takesOut(change) {
			paths = append(paths, change.Path)
			if from := renameSource(change); from != "" {
				paths = append(paths, from)
			}
		}
	}
	for _, oid := range p.targets() {
		if err := p.differences(ctx, dir, oid, "", func(path string) error {
			paths = append(paths, path)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return uniquePaths(paths), nil
}

// takesOut reports a local change the operation removes from the tree. Git
// refuses the other operations rather than let them replace such a file.
func (p *preparedOperation) takesOut(change gitstate.Change) bool {
	r := p.request
	untracked := change.Code == "??"
	switch r.Kind {
	case "reset":
		return (r.Mode == "hard" || r.Mode == "merge" || r.Mode == "keep") && (!untracked || r.IncludeUntracked)
	case "clean":
		return untracked && inRequestedScope(r.Paths, change.Path)
	case "stash":
		return (!untracked || r.IncludeUntracked) && inRequestedScope(r.Paths, change.Path)
	case "checkout":
		return !untracked && r.Action == "paths" && inRequestedScope(r.Paths, change.Path)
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

// unsavedPaths are the files this operation changes whose present text no
// commit holds.
func (p *preparedOperation) unsavedPaths(ctx context.Context, dir string) ([]string, error) {
	if len(p.result.Paths) == 0 || p.request.indexOnly() {
		return nil, nil
	}
	local, err := gitstate.ParseStatus([]byte(p.status))
	if err != nil {
		return nil, err
	}
	changed := make(map[string]bool, len(p.result.Paths))
	for _, path := range p.result.Paths {
		changed[path] = true
	}
	unsaved := []string{}
	for _, change := range local.Changes {
		if changed[change.Path] {
			unsaved = append(unsaved, change.Path)
		}
	}
	replaced, err := p.replacedIgnoredFiles(ctx, dir, changed)
	return uniquePaths(append(unsaved, replaced...)), err
}

// replacedIgnoredFiles are files on disk where a commit this operation goes to
// adds one. Git refuses to replace an untracked file there, except an ignored
// one, which it neither reports as a local change nor asks about.
func (p *preparedOperation) replacedIgnoredFiles(ctx context.Context, dir string, changed map[string]bool) ([]string, error) {
	var replaced []string
	for _, oid := range p.targets() {
		err := p.differences(ctx, dir, oid, "A", func(path string) error {
			if !changed[path] {
				return nil
			}
			files, err := filesInTheWay(dir, path)
			replaced = append(replaced, files...)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return replaced, nil
}

// filesInTheWay are the files that give way when path is written: the file
// there, those in a folder there, or a file where path needs a folder.
func filesInTheWay(dir, path string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(filepath.Join(dir, filepath.FromSlash(path)), func(full string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, full)
		files = append(files, filepath.ToSlash(rel))
		return err
	})
	switch parent := filepath.ToSlash(filepath.Dir(filepath.FromSlash(path))); {
	case errors.Is(err, fs.ErrNotExist):
		return files, nil
	case errors.Is(err, syscall.ENOTDIR) && parent != ".":
		return filesInTheWay(dir, parent)
	default:
		return files, err
	}
}

// targets are the commits the operation goes to from the current one.
func (p *preparedOperation) targets() []string {
	head := p.result.Before.Head
	var targets []string
	for _, oid := range p.refs {
		if oid != "" && head != "" && oid != head {
			targets = append(targets, oid)
		}
	}
	return targets
}

// differences visits the paths that differ between the current commit and oid,
// limited to the kinds of difference filter names; empty means every kind. A
// file name that is not UTF-8 is left out: history has no path for it.
func (p *preparedOperation) differences(ctx context.Context, dir, oid, filter string, visit func(string) error) error {
	args := []string{"diff", "--name-only", "--no-renames", "-z"}
	if filter != "" {
		args = append(args, "--diff-filter="+filter)
	}
	args = append(args, p.result.Before.Head, oid, "--")
	return gitexec.RunRecords(ctx, dir, args, hermeticOpts(0), func(raw []byte) error {
		if len(raw) == 0 {
			return nil
		}
		path, err := gitstate.ParsePath(raw)
		if errors.Is(err, gitstate.ErrUnnamedPath) {
			return nil
		}
		if err != nil {
			return err
		}
		return visit(path)
	})
}

// markUnsaved names the reviewed files whose present text Git keeps nowhere. A
// stash holds the text of the changes it takes away.
func (p *preparedOperation) markUnsaved(ctx context.Context, dir string) error {
	if p.request.Kind == "stash" {
		return nil
	}
	unsaved, err := p.unsavedPaths(ctx, dir)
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
