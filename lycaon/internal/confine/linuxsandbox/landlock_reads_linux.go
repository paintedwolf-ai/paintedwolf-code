//go:build linux

package linuxsandbox

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// maxReadRules bounds the read rules one launch adds for read-denied paths
// that do not exist yet.
const maxReadRules = 4096

// readRules grants reading and executing everywhere except at read-denied
// paths. A placeholder mount covers what a denied path held at launch, but
// nothing covers what another program puts there later, so Landlock holds the
// name: each directory on the way to it may only be listed, and every entry
// beside that way, and the placeholder itself, stays readable. What appears at
// a denied path later is then visible by name but unreadable, and so is
// anything else created after launch in those directories. A denied path inside
// a write root keeps that root's grant; the performer decides it at each open.
func readRules(fs Filesystem) ([]landlockRule, error) {
	var excluded []string
	var placeholders []landlockRule
	for _, hidden := range fs.Hidden {
		hidden = filepath.Clean(hidden)
		if underAny(hidden, fs.WriteRoots) {
			continue
		}
		excluded = append(excluded, hidden)
		if covered, err := coveredByPlaceholder(hidden); err != nil {
			return nil, err
		} else if covered {
			placeholders = append(placeholders, landlockRule{path: hidden, access: landlockReadExecute})
		}
	}
	rules, err := readRulesExcluding(excluded)
	return append(rules, placeholders...), err
}

// coveredByPlaceholder reports whether path is masked, and not something that
// has replaced what was masked.
func coveredByPlaceholder(path string) (bool, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	return isPlaceholder(fd), nil
}

// readRulesExcluding grants read and execute beside exact paths without
// inheriting a read grant from any of their ancestors.
func readRulesExcluding(excluded []string) ([]landlockRule, error) {
	chain := map[string]map[string]bool{}
	for _, path := range excluded {
		for dir, next := filepath.Dir(path), filepath.Base(path); ; dir, next = filepath.Dir(dir), filepath.Base(dir) {
			if chain[dir] == nil {
				chain[dir] = map[string]bool{}
			}
			chain[dir][next] = true
			if dir == "/" {
				break
			}
		}
	}
	if len(chain) == 0 {
		return []landlockRule{{path: "/", access: landlockReadExecute}}, nil
	}
	dirs := make([]string, 0, len(chain))
	for dir := range chain {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	var rules []landlockRule
	for _, dir := range dirs {
		if _, err := os.Lstat(dir); err != nil {
			// A directory on the way that does not exist holds nothing yet.
			continue
		}
		rules = append(rules, landlockRule{path: dir, access: unix.LANDLOCK_ACCESS_FS_READ_DIR})
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, &Unsupported{Code: UnsupportedFilesystemRule, Detail: "list " + dir + " for a read-denied path: " + err.Error()}
		}
		for _, entry := range entries {
			if chain[dir][entry.Name()] || entry.Type()&os.ModeSymlink != 0 {
				// The way on is ruled itself; a link is ruled where it points.
				continue
			}
			rules = append(rules, landlockRule{path: joinName(dir, entry.Name()), access: landlockReadExecute})
		}
		if len(rules) > maxReadRules {
			return nil, &Unsupported{Code: UnsupportedFilesystemRule, Detail: "read-denied paths need more than " + strconv.Itoa(maxReadRules) + " read rules"}
		}
	}
	return rules, nil
}

func underAny(path string, roots []string) bool {
	for _, root := range roots {
		root = filepath.Clean(root)
		if path == root || strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/") {
			return true
		}
	}
	return false
}
