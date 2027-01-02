package sourcescope

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/go-git/go-git/v5/plumbing/format/gitignore"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Ignore rules apply even outside a repository.
const (
	gitIgnoreName = ".gitignore"
	plainIgnore   = ".ignore"
)

var repoLocalExclude = filepath.Join(".git", "info", "exclude")

// IgnoreFilesOf names the files, relative to a folder, whose rules a scope reads
// there. The folder is relative to the scope's root.
func IgnoreFilesOf(relDir string) []string {
	if relDir == "." || relDir == "" {
		return []string{repoLocalExclude, gitIgnoreName, plainIgnore}
	}
	return []string{gitIgnoreName, plainIgnore}
}

// Parsed rules are shared by content and root-relative directory.
const ignoreFileCacheLimit = 8192

// Per-scope caches retain only recently used ancestor rules.
const scopeIgnoreDirectoryLimit = 1024

type ignoreCacheKey struct {
	digest [sha256.Size]byte
	domain string
}

var ignoreFiles = struct {
	mu    sync.Mutex
	files map[ignoreCacheKey][]gitignore.Pattern
}{files: make(map[ignoreCacheKey][]gitignore.Pattern)}

// directoryRules are the ignore rules a folder declares itself. An error means
// that it has rules which could not be read, so nothing below it can be decided.
type directoryRules struct {
	patterns []gitignore.Pattern
	err      error
}

// An absent, linked or non-regular ignore file declares no rule.
func ignorePatternsFromRoot(root *os.Root, rel string, domain []string) ([]gitignore.Pattern, error) {
	cleanRel := filepath.Clean(filepath.FromSlash(rel))
	if cleanRel == "." || !filepath.IsLocal(cleanRel) {
		return nil, nil
	}
	linfo, err := root.Lstat(cleanRel)
	if err != nil {
		if fspath.Gone(err) || behindLink(root, cleanRel) {
			return nil, nil
		}
		return nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil
	}
	data, err := readIgnoreFile(root, cleanRel, linfo)
	if fspath.Gone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	key := ignoreCacheKey{digest: sha256.Sum256(data), domain: strings.Join(domain, "/")}
	ignoreFiles.mu.Lock()
	cached, ok := ignoreFiles.files[key]
	ignoreFiles.mu.Unlock()
	if ok {
		return cached, nil
	}
	patterns := parseIgnore(data, domain)
	ignoreFiles.mu.Lock()
	if len(ignoreFiles.files) >= ignoreFileCacheLimit {
		clear(ignoreFiles.files)
	}
	ignoreFiles.files[key] = patterns
	ignoreFiles.mu.Unlock()
	return patterns, nil
}

func readIgnoreFile(root *os.Root, rel string, found os.FileInfo) ([]byte, error) {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(found, opened) {
		return nil, fmt.Errorf("%s was replaced while it was read", filepath.ToSlash(rel))
	}
	return io.ReadAll(f)
}

// behindLink reports that a folder on the way to rel is a link, which no rule
// is read through.
func behindLink(root *os.Root, rel string) bool {
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		if info, err := root.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func parseIgnore(data []byte, domain []string) []gitignore.Pattern {
	var out []gitignore.Pattern
	for raw := range bytes.Lines(data) {
		line := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, parsePattern(line, domain))
	}
	return out
}

// namePattern is a rule for one name, or for the names with one ending. Most
// rules are, and each is compared with every part of every path.
type namePattern struct {
	domain  []string
	name    string
	ending  bool
	dirOnly bool
	result  gitignore.MatchResult
}

// parsePattern reads a rule as gitignore.ParsePattern does.
func parsePattern(line string, domain []string) gitignore.Pattern {
	name, include := strings.CutPrefix(line, "!")
	name, dirOnly := strings.CutSuffix(strings.TrimRight(name, " "), "/")
	name, ending := strings.CutPrefix(name, "*")
	if strings.ContainsAny(name, `*?[\/`) {
		return gitignore.ParsePattern(line, domain)
	}
	p := &namePattern{domain: domain, name: name, ending: ending, dirOnly: dirOnly, result: gitignore.Exclude}
	if include {
		p.result = gitignore.Include
	}
	return p
}

func (p *namePattern) Match(path []string, isDir bool) gitignore.MatchResult {
	if len(path) <= len(p.domain) || !slices.Equal(path[:len(p.domain)], p.domain) {
		return gitignore.NoMatch
	}
	path = path[len(p.domain):]
	i := slices.IndexFunc(path, func(part string) bool {
		return part == p.name || p.ending && strings.HasSuffix(part, p.name)
	})
	if i < 0 || p.dirOnly && !isDir && i == len(path)-1 {
		return gitignore.NoMatch
	}
	return p.result
}

func readDirectoryRules(rootAbs, relDir string) directoryRules {
	root, err := os.OpenRoot(rootAbs)
	if err != nil {
		// A walk of the root meets the same error and reports it.
		return directoryRules{}
	}
	defer func() { _ = root.Close() }()
	baseRel := ""
	var domain []string
	if relDir != "." && relDir != "" {
		baseRel = filepath.FromSlash(relDir)
		domain = strings.Split(relDir, "/")
	}
	var out directoryRules
	for _, name := range IgnoreFilesOf(relDir) {
		patterns, err := ignorePatternsFromRoot(root, filepath.Join(baseRel, name), domain)
		if err != nil && out.err == nil {
			out.err = err
		}
		out.patterns = append(out.patterns, patterns...)
	}
	return out
}

// Deeper files and later patterns take precedence.
func lastMatch(stack [][]gitignore.Pattern, segments []string, isDir bool) gitignore.MatchResult {
	for i := len(stack) - 1; i >= 0; i-- {
		file := stack[i]
		for j := len(file) - 1; j >= 0; j-- {
			if result := file[j].Match(segments, isDir); result != gitignore.NoMatch {
				return result
			}
		}
	}
	return gitignore.NoMatch
}
