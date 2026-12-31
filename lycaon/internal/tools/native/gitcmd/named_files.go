package gitcmd

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// namedFiles are the files a read form's operands name: those Git takes as
// paths, and the PATH of a REV:PATH.
func namedFiles(argv commandprogram.BoundArgv, parsed *command, directory string) []string {
	before, after := parsed.beforeDash, parsed.afterDash
	at := func(path string) string {
		if filepath.IsAbs(path) {
			return filepath.Clean(path)
		}
		return filepath.Join(directory, path)
	}
	exists := func(path string) bool { _, err := os.Lstat(at(path)); return err == nil }
	switch argv.Command {
	case "git status", "git ls-files", "git check-ignore":
		before, after = nil, append(slices.Clone(before), after...)
	case "git blame":
		// Without --, Git takes FILE REV as well as REV FILE.
		if len(after) == 0 && len(before) > 0 {
			after = before[len(before)-1:]
			if files := slices.DeleteFunc(slices.Clone(before), func(word string) bool { return !exists(word) }); len(files) > 0 {
				after = files
			}
			before = nil
		}
	case "git ls-tree":
		if len(before) > 1 {
			before, after = before[:1], append(slices.Clone(before[1:]), after...)
		}
	case "git grep":
		_, before, after = grepWords(argv, parsed)
	case "git diff", "git log", "git show", "git shortlog", "git cat-file", "git rev-parse":
	default:
		return nil
	}
	var files []string
	for _, operand := range before {
		if named, ok := revisionPath(operand); ok {
			if repo, err := gitrepo.Discover(directory); err == nil && repo.Root != "" && named != "" {
				files = append(files, revisionFile(directory, repo.Root, named))
			}
			continue
		}
		// Without --, Git takes an operand as a path when the file exists.
		if len(after) == 0 && exists(operand) {
			files = append(files, at(operand))
		}
	}
	for _, path := range after {
		if !strings.HasPrefix(path, ":") {
			files = append(files, at(path))
		}
	}
	return files
}

// revisionFile resolves the PATH of REV:PATH: from dir when it starts with a dot
// segment, else from the repository's top folder.
func revisionFile(dir, repoDir, named string) string {
	if named == "." || named == ".." || strings.HasPrefix(named, "./") || strings.HasPrefix(named, "../") {
		return filepath.Join(dir, filepath.FromSlash(named))
	}
	return filepath.Join(repoDir, filepath.FromSlash(named))
}

// revisionPath returns the PATH of a REV:PATH or :[STAGE:]PATH operand. A colon
// inside braces belongs to the revision, and one that starts a commit search or
// a pathspec's magic names no revision's file.
func revisionPath(operand string) (string, bool) {
	depth := 0
	for i, char := range operand {
		switch char {
		case '{':
			depth++
		case '}':
			depth--
		case ':':
			if depth > 0 {
				continue
			}
			rest := operand[i+1:]
			if i > 0 {
				return rest, true
			}
			if len(rest) > 1 && rest[0] >= '0' && rest[0] <= '3' && rest[1] == ':' {
				return rest[2:], true
			}
			return rest, rest != "" && !strings.ContainsRune("/(!^:", rune(rest[0]))
		}
	}
	return "", false
}
