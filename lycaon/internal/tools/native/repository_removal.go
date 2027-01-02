package native

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// storeScan finds the Git stores in a folder that is removed as a whole: each
// .git folder, and each bare repository. A .git file points to a store elsewhere.
type storeScan struct {
	folder string
	parts  map[string]int
	stores []string
}

// bareParts are the entries by which Git itself knows a repository folder.
var bareParts = map[string]int{"HEAD": 1, "objects": 2, "refs": 4}

// InRepositoryMetadata reports an entry of a repository's .git, or that .git itself.
func InRepositoryMetadata(rel string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(rel), "/"), func(part string) bool {
		return strings.EqualFold(part, ".git")
	})
}

func (s *storeScan) visit(rel string, folder bool) {
	parent, name := filepath.Dir(rel), filepath.Base(rel)
	if InRepositoryMetadata(parent) {
		return
	}
	if strings.EqualFold(name, ".git") {
		if folder {
			s.stores = append(s.stores, filepath.Join(s.folder, rel))
		}
		return
	}
	part := bareParts[name]
	if part == 0 || folder == (name == "HEAD") {
		return
	}
	if s.parts == nil {
		s.parts = map[string]int{}
	}
	if s.parts[parent] |= part; s.parts[parent] == 7 {
		s.stores = append(s.stores, filepath.Join(s.folder, parent))
	}
}

// storesIn lists the Git stores in folder.
func storesIn(ctx context.Context, folder string) ([]string, error) {
	scan := storeScan{folder: folder}
	err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rel, err := filepath.Rel(folder, path); err != nil || rel == "." {
			return err
		} else if scan.visit(rel, entry.IsDir()); entry.IsDir() && strings.EqualFold(entry.Name(), ".git") {
			return fs.SkipDir
		}
		return ctx.Err()
	})
	return scan.stores, err
}

// checkStoresUnused refuses to remove a store that a folder outside the removal
// still works with, and the folder of an attached project with its repository.
func checkStoresUnused(tc tools.ToolContext, folder, display string, stores []string) error {
	if len(stores) == 0 {
		return nil
	}
	removed := fspath.CanonicalPath(folder)
	inside := func(path string) bool {
		path = fspath.CanonicalPath(path)
		return path != "" && confine.PathAtOrUnder(path, removed)
	}
	refuse := func(user string, attached bool) error {
		return &toolrejection.ToolReject{Code: policycode.GitRepositoryInUse, Data: map[string]any{
			"path": filepath.ToSlash(display), "repository_user": filepath.ToSlash(user), "repository_user_attached": attached,
		}}
	}
	for _, root := range tc.Source.Roots {
		if root.Path == "" {
			continue
		}
		used := inside(root.Path)
		if repo, err := gitrepo.Discover(root.Path); err == nil {
			used = used || inside(repo.GitDir) || inside(repo.CommonDir)
		} else if !errors.Is(err, gitrepo.ErrNotRepository) {
			return err
		}
		if used {
			return refuse(root.Path, true)
		}
	}
	for _, store := range stores {
		registered, err := os.ReadDir(filepath.Join(store, "worktrees"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		for _, entry := range registered {
			admin := filepath.Join(store, "worktrees", entry.Name())
			file, err := fseffect.OpenRead(fseffect.Location{Root: admin, Rel: "gitdir"})
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			pointer, err := io.ReadAll(file)
			_ = file.Close()
			if err != nil {
				return err
			}
			link := strings.TrimSpace(string(pointer))
			if !filepath.IsAbs(link) {
				link = filepath.Join(admin, link)
			}
			if _, err := os.Lstat(link); err == nil && !inside(link) {
				return refuse(filepath.Dir(link), false)
			}
		}
	}
	return nil
}

// CheckRepositoriesUnused refuses before removal starts when any folder holds
// a Git store that an attached project or another worktree still uses.
func CheckRepositoriesUnused(ctx context.Context, tc tools.ToolContext, folders []string) error {
	for _, folder := range folders {
		stores, err := storesIn(ctx, folder)
		if err != nil {
			return err
		}
		display := folder
		if _, rel, ok := tc.SourceLocation(folder); ok {
			display = rel
		}
		if err := checkStoresUnused(tc, folder, display, stores); err != nil {
			return err
		}
	}
	return nil
}

// repositoryKeptWhole reports whether the host keeps a removed folder whole
// for undo.
func repositoryKeptWhole(tc tools.ToolContext, m agentMutation) bool {
	_, recoverable := recoverableRemoval(tc, m)
	return recoverable && !m.Unrecoverable && m.Recursive
}

// repositoriesToAsk is how many repositories a person is asked about before
// their folder goes. The chat's scratch is its own, and a removal the host
// keeps whole for undo stays quiet.
func repositoriesToAsk(tc tools.ToolContext, m agentMutation, stores []string) int {
	if len(stores) == 0 || tc.InSessionScratch(m.AbsPath) || repositoryKeptWhole(tc, m) {
		return 0
	}
	return len(stores)
}

// addRepositoryNote says what goes with the folder when the host cannot keep
// it whole for undo.
func addRepositoryNote(ctx context.Context, display string, m *agentMutation) error {
	if m.Repositories == 0 {
		return nil
	}
	note, err := guidance.RenderGuidance(ctx, "utility/source-remove-repository", map[string]any{
		"path": display, "repositories": m.Repositories, "moved": m.MovedToAbsPath != "",
	})
	m.MetadataChange = strings.TrimSpace(m.MetadataChange + "\n" + note)
	return err
}

// WholeRepositories returns the topmost folders that hold a repository and that
// the removal of these entries takes with everything in them.
func WholeRepositories(ctx context.Context, removed []string) ([]string, error) {
	entries := make(map[string]bool, len(removed))
	for _, path := range removed {
		entries[filepath.Clean(path)] = true
	}
	holds := map[string]bool{}
	for path := range entries {
		folder := filepath.Dir(path)
		switch name := filepath.Base(path); {
		case strings.EqualFold(name, ".git"), name == "HEAD" && entries[filepath.Join(folder, "objects")] && entries[filepath.Join(folder, "refs")]:
			if entries[folder] && !InRepositoryMetadata(folder) {
				holds[folder] = true
			}
		}
	}
	var whole []string
	for _, folder := range slices.Sorted(func(yield func(string) bool) {
		for folder := range holds {
			if !yield(folder) {
				return
			}
		}
	}) {
		if slices.ContainsFunc(whole, func(above string) bool { return confine.PathAtOrUnder(folder, above) }) {
			continue
		}
		complete := true
		err := filepath.WalkDir(folder, func(path string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entries[path] {
				complete = false
				return fs.SkipAll
			}
			return ctx.Err()
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if complete && err == nil {
			whole = append(whole, folder)
		}
	}
	return whole, nil
}
