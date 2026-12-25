package fspath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FollowLinks resolves every link on the way to an absolute address and shows
// each to visit. What the address names may be missing. An error comes with
// the address as far as it was resolved.
func FollowLinks(address string, visit func(link string)) (string, error) {
	if !filepath.IsAbs(address) {
		return "", fmt.Errorf("symbolic link target must resolve to an absolute path")
	}
	volume := filepath.VolumeName(address)
	root := volume + string(filepath.Separator)
	remaining := strings.Split(strings.TrimPrefix(address[len(volume):], string(filepath.Separator)), string(filepath.Separator))
	current := root
	links := 0
	for len(remaining) > 0 {
		part := remaining[0]
		remaining = remaining[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			current = filepath.Dir(current)
			continue
		}
		candidate := filepath.Join(current, part)
		info, err := os.Lstat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			return filepath.Join(append([]string{candidate}, remaining...)...), nil
		}
		if err != nil {
			return filepath.Join(append([]string{candidate}, remaining...)...), err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			current = candidate
			continue
		}
		visit(candidate)
		links++
		if links > 40 {
			return "", fmt.Errorf("symbolic link target has too many links")
		}
		text, err := os.Readlink(candidate)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(text) {
			volume = filepath.VolumeName(text)
			current = volume + string(filepath.Separator)
			text = strings.TrimPrefix(text[len(volume):], string(filepath.Separator))
		}
		remaining = append(strings.Split(text, string(filepath.Separator)), remaining...)
	}
	return current, nil
}
