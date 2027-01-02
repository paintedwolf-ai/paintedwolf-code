package gitrepo

import (
	"os"
	"path/filepath"
	"strings"
)

// RunsHooksFrom reports whether path is, or lies in, a folder from which Git
// runs hooks: the hooks folder of a repository, or the folder that the
// configuration of the repository around path names. A repository elsewhere that
// names the folder is not seen. A folder that cannot be checked counts as one.
func RunsHooksFrom(path string) bool {
	clean := CanonicalDir(path)
	if clean == "" {
		return false
	}
	for dir := clean; filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		if !strings.EqualFold(filepath.Base(dir), "hooks") {
			continue
		}
		if repository, err := checkBareRepository(filepath.Dir(dir)); repository || err != nil {
			return true
		}
	}
	hooks := configuredHooks(filepath.Dir(clean))
	if hooks == "" {
		return false
	}
	rel, err := filepath.Rel(hooks, clean)
	return err == nil && filepath.IsLocal(rel)
}

// configuredHooks is the folder that core.hooksPath of the repository around dir
// names, or "".
func configuredHooks(dir string) string {
	repo, err := Discover(dir)
	if err != nil {
		return ""
	}
	configured := ""
	for _, file := range repo.LocalConfigFiles() {
		if value, ok := readCoreConfigValue(file, "hookspath"); ok {
			configured = strings.TrimSpace(value)
		}
	}
	if configured == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(configured, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		configured = filepath.Join(home, rest)
	}
	return CanonicalDir(resolveAgainst(repo.Root, configured))
}
