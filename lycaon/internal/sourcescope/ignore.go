package sourcescope

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"github.com/lycaon/lycaon/internal/pathreads"
)

// Ignore rules apply even outside a repository.
const (
	gitIgnoreName = ".gitignore"
	plainIgnore   = ".ignore"
)

var repoLocalExclude = filepath.Join(".git", "info", "exclude")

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

// maxIgnoreFileBytes caps a single ignore file read.
var maxIgnoreFileBytes int64 = 1 << 20

// Unreadable, non-regular, symlinked, or oversized ignore files contribute no patterns.
func ignorePatternsFromRoot(root *os.Root, rel string, domain []string) []gitignore.Pattern {
	cleanRel := filepath.Clean(filepath.FromSlash(rel))
	if cleanRel == "." || !filepath.IsLocal(cleanRel) {
		return nil
	}
	linfo, err := root.Lstat(cleanRel)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() || linfo.Size() > maxIgnoreFileBytes {
		return nil
	}
	f, err := root.Open(cleanRel)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) || finfo.Size() > maxIgnoreFileBytes {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxIgnoreFileBytes+1))
	if err != nil || int64(len(data)) > maxIgnoreFileBytes {
		return nil
	}
	key := ignoreCacheKey{digest: sha256.Sum256(data), domain: strings.Join(domain, "/")}
	ignoreFiles.mu.Lock()
	cached, ok := ignoreFiles.files[key]
	ignoreFiles.mu.Unlock()
	if ok {
		return cached
	}
	patterns := parseIgnore(data, domain)
	ignoreFiles.mu.Lock()
	if len(ignoreFiles.files) >= ignoreFileCacheLimit {
		clear(ignoreFiles.files)
	}
	ignoreFiles.files[key] = patterns
	ignoreFiles.mu.Unlock()
	return patterns
}

func parseIgnore(data []byte, domain []string) []gitignore.Pattern {
	var out []gitignore.Pattern
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, gitignore.ParsePattern(line, domain))
	}
	return out
}

func directoryPatterns(rootAbs, relDir string, reads pathreads.Observer) ([]gitignore.Pattern, error) {
	root, err := os.OpenRoot(rootAbs)
	if err != nil {
		return nil, nil
	}
	defer func() { _ = root.Close() }()
	baseRel := ""
	var domain []string
	if relDir != "." && relDir != "" {
		baseRel = filepath.FromSlash(relDir)
		domain = strings.Split(relDir, "/")
	}
	var out []gitignore.Pattern
	files := []string{filepath.Join(baseRel, gitIgnoreName), filepath.Join(baseRel, plainIgnore)}
	if baseRel == "" {
		files = append([]string{repoLocalExclude}, files...)
	}
	for _, file := range files {
		if err := reads.Entry(filepath.Join(rootAbs, file)); err != nil {
			return nil, err
		}
		out = append(out, ignorePatternsFromRoot(root, file, domain)...)
	}
	return out, nil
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
