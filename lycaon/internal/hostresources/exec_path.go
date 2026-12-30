package hostresources

import (
	"errors"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/exec"
)

// Resolve executable directories at invocation time so helper lookup follows moved binaries.
func (s *Service) execPathExtra(byID map[string]Definition, ids []string, resolved map[string]State) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if _, permitted := resolved[id]; !permitted {
			continue
		}
		def, known := byID[id]
		if !known {
			continue
		}
		realization := realizationForPlatform(def.Realizations, s.env.platform)
		if realization == nil {
			continue
		}
		for _, name := range executableNames(realization.Discover) {
			dir, ok := s.canonicalExecutableDir(name)
			if !ok {
				continue
			}
			if _, duplicate := seen[dir]; duplicate {
				continue
			}
			seen[dir] = struct{}{}
			out = append(out, dir)
			break
		}
	}
	return out
}

// Only fully resolved executable directories enter the child’s PATH.
func (s *Service) canonicalExecutableDir(name string) (string, bool) {
	found, err := s.env.lookPath(name)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(found)
	if err != nil {
		return "", false
	}
	dir := filepath.Dir(resolved)
	info, err := s.env.stat(dir)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return dir, true
}

// ExecutableAlternates returns the other names the catalog declares for the
// executable called name that resolve on this device, in declared order.
func (s *Service) ExecutableAlternates(name string) []string {
	if s == nil || name == "" {
		return nil
	}
	s.mu.Lock()
	defs := append([]Definition(nil), s.defs...)
	s.mu.Unlock()
	seen := map[string]struct{}{name: {}}
	var out []string
	for _, def := range defs {
		realization := realizationForPlatform(def.Realizations, s.env.platform)
		if realization == nil {
			continue
		}
		names := executableNames(realization.Discover)
		if !stringSetIncludes(names, name) {
			continue
		}
		for _, candidate := range names {
			if _, dup := seen[candidate]; dup {
				continue
			}
			seen[candidate] = struct{}{}
			if _, err := s.env.lookPath(candidate); err == nil {
				out = append(out, candidate)
			}
		}
	}
	return out
}

// executableNames collects the names an expression tree would look up, in order.
func executableNames(expr Expression) []string {
	if expr.Executable != nil {
		return append([]string(nil), expr.Executable.Names...)
	}
	var out []string
	for _, child := range append(append([]Expression(nil), expr.All...), expr.Any...) {
		out = append(out, executableNames(child)...)
	}
	return out
}

func (s *Service) definitionsByID() map[string]Definition {
	s.mu.Lock()
	defer s.mu.Unlock()
	byID := make(map[string]Definition, len(s.defs))
	for _, def := range s.defs {
		byID[def.ID] = def
	}
	return byID
}

// resolvedLookPath searches the resolved PATH children run with, so discovery
// and execution agree on what is installed.
func resolvedLookPath(name string) (string, error) {
	return lookPathIn(filepath.SplitList(exec.EffectivePathValue()), os.Stat)(name)
}

// lookPathIn searches an explicit directory list instead of the process PATH.
func lookPathIn(dirs []string, stat func(string) (os.FileInfo, error)) func(string) (string, error) {
	return func(name string) (string, error) {
		name = strings.TrimSpace(name)
		if name == "" {
			return "", osexec.ErrNotFound
		}
		if strings.ContainsRune(name, filepath.Separator) {
			ok, err := executableFile(name, stat)
			if ok {
				return name, nil
			}
			if err != nil {
				return "", err
			}
			return "", osexec.ErrNotFound
		}
		var firstErr error
		for _, dir := range dirs {
			candidate := filepath.Join(dir, name)
			ok, err := executableFile(candidate, stat)
			if ok {
				return candidate, nil
			}
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if firstErr != nil {
			return "", firstErr
		}
		return "", osexec.ErrNotFound
	}
}

func executableFile(path string, stat func(string) (os.FileInfo, error)) (bool, error) {
	info, err := stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		return false, err
	}
	if info.IsDir() {
		return false, nil
	}
	return info.Mode().Perm()&0o111 != 0, nil
}
