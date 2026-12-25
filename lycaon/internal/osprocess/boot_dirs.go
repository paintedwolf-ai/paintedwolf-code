package osprocess

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// bootTagLength keeps the paths below a tagged directory short enough for sockets.
const bootTagLength = 8

// TagWithBoot ends prefix with this boot, for the name of a directory that only
// processes use. The boot is what ends all of them for certain: a process may
// outlive the engine that started it.
func TagWithBoot(prefix string) string {
	id, _ := BootID()
	return prefix + bootTag(id) + "-"
}

func bootTag(id string) string {
	id = strings.ToLower(id)
	if len(id) < bootTagLength {
		return "unknown"
	}
	return id[:bootTagLength]
}

// EndedBootDirs lists the directories in parent whose prefix carries an earlier
// boot. Every other entry, and everything while this boot is unknown, is left out.
func EndedBootDirs(parent, prefix string) ([]string, error) {
	id, ok := BootID()
	if !ok {
		return nil, nil
	}
	return endedBootDirs(parent, prefix, bootTag(id))
}

func endedBootDirs(parent, prefix, current string) ([]string, error) {
	entries, err := os.ReadDir(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ended []string
	for _, entry := range entries {
		rest, tagged := strings.CutPrefix(entry.Name(), prefix)
		tag, _, separated := strings.Cut(rest, "-")
		if entry.IsDir() && tagged && separated && isBootTag(tag) && tag != current {
			ended = append(ended, filepath.Join(parent, entry.Name()))
		}
	}
	return ended, nil
}

func isBootTag(tag string) bool {
	return len(tag) == bootTagLength && strings.Trim(tag, "0123456789abcdef") == ""
}
