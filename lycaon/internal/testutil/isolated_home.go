package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

// IsolateHome gives the test an empty home folder and returns its canonical
// path. See [UseHome].
func IsolateHome(t testing.TB) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	FailErr(t, "resolve test home", err)
	UseHome(t, home)
	return home
}

// UseHome makes home the only source of per-user state for this test: the host
// configuration root and its channel, the XDG folders and Git's settings. Every
// build then stores host state under home, also a release build, which ignores
// LYCAON_CONFIG_DIR. A repository selected by the caller's Git variables is
// dropped. Callers must not run in parallel.
func UseHome(t testing.TB, home string) {
	t.Helper()
	for name, value := range map[string]string{
		"HOME":              home,
		"USERPROFILE":       home,
		"LYCAON_CONFIG_DIR": "",
		"LYCAON_DEV":        "",
		"LYCAON_HARNESS":    "",

		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_DATA_HOME":   filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME":  filepath.Join(home, ".cache"),
		"XDG_CONFIG_DIRS": filepath.Join(home, "etc", "xdg"),

		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_CONFIG_NOSYSTEM": "1",
	} {
		t.Setenv(name, value)
	}
	// Git takes an empty variable for a value, so these must be absent.
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY"} {
		t.Setenv(name, "") // Restores the caller's value on cleanup.
		FailErr(t, "unset "+name, os.Unsetenv(name))
	}
}
