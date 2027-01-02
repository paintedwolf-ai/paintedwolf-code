package fspath

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// PersonalFolders returns where this system keeps the folders that macOS names
// Desktop, Documents, Downloads, Pictures, Music and Movies in home. The
// person's desktop sets them in user-dirs.dirs, often in their own language.
func PersonalFolders(home string) map[string]string {
	folders := map[string]string{"Movies": filepath.Join(home, "Videos")}
	config := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(config) {
		config = filepath.Join(home, ".config")
	}
	file, err := os.Open(filepath.Join(config, "user-dirs.dirs"))
	if err != nil {
		return folders
	}
	defer func() { _ = file.Close() }()
	names := map[string]string{
		"XDG_DESKTOP_DIR": "Desktop", "XDG_DOCUMENTS_DIR": "Documents", "XDG_DOWNLOAD_DIR": "Downloads",
		"XDG_PICTURES_DIR": "Pictures", "XDG_MUSIC_DIR": "Music", "XDG_VIDEOS_DIR": "Movies",
	}
	for lines := bufio.NewScanner(file); lines.Scan(); {
		key, value, _ := strings.Cut(strings.TrimSpace(lines.Text()), "=")
		name := names[strings.TrimSpace(key)]
		if name == "" {
			continue
		}
		path := userFolder(home, strings.TrimSpace(value))
		if path == "" {
			delete(folders, name)
			continue
		}
		folders[name] = path
	}
	return folders
}

// userFolder reads one quoted value: a path below $HOME or an absolute one. A
// folder that is set to the home folder or to one above it is not set.
func userFolder(home, value string) string {
	value, quoted := strings.CutPrefix(value, `"`)
	value, closed := strings.CutSuffix(value, `"`)
	if !quoted || !closed {
		return ""
	}
	var path strings.Builder
	if rest, below := strings.CutPrefix(value, "$HOME/"); below {
		path.WriteString(home + "/")
		value = rest
	} else if !strings.HasPrefix(value, "/") {
		return ""
	}
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) {
			i++
		}
		path.WriteByte(value[i])
	}
	folder := filepath.Clean(path.String())
	if rel, err := filepath.Rel(folder, filepath.Clean(home)); err != nil || filepath.IsLocal(rel) {
		return ""
	}
	return folder
}
