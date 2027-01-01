package fspath_test

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The folders are where the person's desktop puts them. One set to the home
// folder, or to a folder above it, is not set.
func TestPersonalFoldersFollowTheDesktop(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	if got := fspath.PersonalFolders(home); !maps.Equal(got, map[string]string{"Movies": filepath.Join(home, "Videos")}) {
		t.Errorf("without a file: %v", got)
	}
	testutil.FailErr(t, "create config", os.MkdirAll(filepath.Join(home, ".config"), 0o700))
	testutil.FailErr(t, "write folders", os.WriteFile(filepath.Join(home, ".config", "user-dirs.dirs"), []byte(`# made by the desktop
XDG_DESKTOP_DIR="$HOME/"
XDG_DOCUMENTS_DIR="$HOME/Dokumente"
XDG_DOWNLOAD_DIR="/data/My \"own\" files"
XDG_TEMPLATES_DIR="$HOME/Vorlagen"
XDG_PICTURES_DIR=Bilder
XDG_MUSIC_DIR="/"
XDG_VIDEOS_DIR="$HOME/Medien/Filme/"
`), 0o600))
	want := map[string]string{
		"Documents": filepath.Join(home, "Dokumente"), "Downloads": `/data/My "own" files`, "Movies": filepath.Join(home, "Medien", "Filme"),
	}
	if got := fspath.PersonalFolders(home); !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
