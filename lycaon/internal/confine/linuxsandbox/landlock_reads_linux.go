//go:build linux

package linuxsandbox

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

// readRules grants reading and executing everywhere except at a read-denied
// path. A rule belongs to the object it was made for, so each directory on the
// way to a denied path may only be listed, and every entry beside that way is
// granted by itself. Whatever another program puts at a denied path while the
// command runs has no rule and stays unreadable, whether the path existed at
// launch or not. So does anything else created in those directories. Where the
// path existed, its placeholder is granted, so it reads as empty. A denied path
// inside a write root keeps that root's grant.
func readRules(fs Filesystem) ([]landlockRule, error) {
	var excluded []string
	for _, hidden := range fs.Hidden {
		if hidden = filepath.Clean(hidden); !underAny(hidden, fs.WriteRoots) {
			excluded = append(excluded, hidden)
		}
	}
	rules, err := readRulesExcluding(excluded)
	if err != nil {
		return nil, err
	}
	for _, hidden := range excluded {
		rules = append(rules, landlockRule{path: hidden, access: landlockReadExecute, mountedOnly: true})
	}
	return rules, nil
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
		if errors.Is(err, os.ErrPermission) {
			// Entries that cannot be listed cannot be granted one by one.
			continue
		}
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
