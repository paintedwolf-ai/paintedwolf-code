package repochange

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// linkedCheckoutFiles are the files of a linked checkout's administrative
// folder that say where it is and what it has checked out.
var linkedCheckoutFiles = []string{"gitdir", "commondir", "HEAD", "locked"}

// refSurfaces names the git files whose content decides HeadMoved and
// IndexChanged for one checkout.
type refSurfaces struct {
	gitDir       string
	commonDir    string
	worktreesDir string
}

func (s refSurfaces) index() string { return filepath.Join(s.gitDir, "index") }

// single lists the files outside any folder of refs, logs or checkouts.
func (s refSurfaces) single() []string {
	return []string{
		filepath.Join(s.gitDir, "HEAD"),
		filepath.Join(s.gitDir, "packed-refs"),
		filepath.Join(s.commonDir, "HEAD"),
		filepath.Join(s.commonDir, "packed-refs"),
	}
}

func (s refSurfaces) heads() string     { return filepath.Join(s.commonDir, "refs", "heads") }
func (s refSurfaces) logs() string      { return filepath.Join(s.gitDir, "logs") }
func (s refSurfaces) checkouts() string {
	if s.worktreesDir != "" {
		return s.worktreesDir
	}
	return filepath.Join(s.commonDir, "worktrees")
}

// decides reports whether path, once it exists as a file, is listed by files.
func (s refSurfaces) decides(path string) bool {
	if path == s.index() || slices.Contains(s.single(), path) {
		return true
	}
	if pathBeneath(s.heads(), path) || pathBeneath(s.logs(), path) {
		return true
	}
	return filepath.Dir(filepath.Dir(path)) == s.checkouts() &&
		slices.Contains(linkedCheckoutFiles, filepath.Base(path))
}

// holdsFiles reports whether path is or may be a folder that holds such files.
func (s refSurfaces) holdsFiles(path string) bool {
	return path == s.checkouts() || filepath.Dir(path) == s.checkouts() || pathBeneath(s.heads(), path)
}

// files lists the files that exist now and those a linked checkout may have.
// folder, when set, receives each folder to register before it is listed.
func (s refSurfaces) files(folder func(string)) []string {
	files := append([]string{s.index()}, s.single()...)
	for _, root := range []string{s.logs(), s.heads()} {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr == nil && entry != nil {
				if !entry.IsDir() {
					files = append(files, path)
				} else if folder != nil && root == s.heads() && path != root {
					folder(path)
				}
			}
			return nil
		})
	}
	if folder != nil {
		if info, err := os.Stat(s.checkouts()); err == nil && info.IsDir() {
			folder(s.checkouts())
		}
	}
	entries, err := os.ReadDir(s.checkouts())
	if err != nil {
		return files
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		admin := filepath.Join(s.checkouts(), entry.Name())
		if folder != nil {
			folder(admin)
		}
		for _, name := range linkedCheckoutFiles {
			files = append(files, filepath.Join(admin, name))
		}
	}
	return files
}

func pathBeneath(folder, path string) bool {
	rel, err := filepath.Rel(folder, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}
