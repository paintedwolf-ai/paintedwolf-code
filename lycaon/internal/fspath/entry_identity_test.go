//go:build darwin || linux

package fspath_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// entryKinds make one entry of each kind that has an identity.
var entryKinds = map[string]func(path string) error{
	"file":   func(path string) error { return os.WriteFile(path, []byte("content"), 0o600) },
	"folder": func(path string) error { return os.Mkdir(path, 0o700) },
	"link":   func(path string) error { return os.Symlink("nowhere", path) },
}

// identities reads the identity by path and, where the entry opens, by handle.
func identities(t *testing.T, kind, path string) []string {
	t.Helper()
	id, err := fspath.EntryIdentity(path)
	testutil.FailErr(t, "identity by path", err)
	if kind == "link" {
		return []string{id}
	}
	held, err := os.Open(path)
	testutil.FailErr(t, "open the entry", err)
	defer func() { _ = held.Close() }()
	byHandle, err := fspath.FileIdentity(held)
	testutil.FailErr(t, "identity by handle", err)
	return []string{id, byHandle}
}

// atAnotherDevice is the identity as recorded before a restart renumbered the device.
func atAnotherDevice(id string) string {
	_, rest, _ := strings.Cut(id, ":")
	return "9999:" + rest
}

// What leaves an entry the same leaves its identity the same.
func TestIdentityStaysWithTheEntry(t *testing.T) {
	move := func(path string) (string, error) { return path + "-moved", os.Rename(path, path+"-moved") }
	setTime := func(at time.Time) func(string) (string, error) {
		return func(path string) (string, error) { return path, os.Chtimes(path, at, at) }
	}
	operations := map[string]func(path string) (string, error){
		"move":            move,
		"older time":      setTime(time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)),
		"newer time":      setTime(time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)),
		"mode":            func(path string) (string, error) { return path, os.Chmod(path, 0o755) },
		"entry beside it": func(path string) (string, error) { return path, os.WriteFile(path+"-beside", nil, 0o600) },
		"content": func(path string) (string, error) {
			if info, err := os.Stat(path); err == nil && info.IsDir() {
				return path, os.WriteFile(filepath.Join(path, "new"), nil, 0o600)
			}
			return path, os.WriteFile(path, []byte(strings.Repeat("longer", 10_000)), 0o600)
		},
	}
	for kind, create := range entryKinds {
		for name, operate := range operations {
			if kind == "link" && name != "move" && name != "entry beside it" {
				continue // The others would reach what the link points to.
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "entry")
				testutil.FailErr(t, "create", create(path))
				before := identities(t, kind, path)
				path, err := operate(path)
				testutil.FailErr(t, name, err)
				for _, now := range identities(t, kind, path) {
					for _, was := range before {
						if now != was || !fspath.SameEntryAcrossRestart(atAnotherDevice(was), now) || !fspath.SameIncarnation(atAnotherDevice(was), now) {
							t.Errorf("identity %q became %q", was, now)
						}
					}
				}
			})
		}
	}
}

// Whatever puts another entry at the name gives it another identity, however
// soon it follows and whatever number it gets.
func TestIdentityTellsAReplacementApart(t *testing.T) {
	replacements := map[string]func(path string, create func(string) error) error{
		"deleted and created": func(path string, create func(string) error) error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return create(path)
		},
		"another moved over it": func(path string, create func(string) error) error {
			if err := create(path + "-next"); err != nil {
				return err
			}
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.Rename(path+"-next", path)
		},
	}
	for kind, create := range entryKinds {
		for name, replace := range replacements {
			t.Run(kind+"/"+name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "entry")
				testutil.FailErr(t, "create", create(path))
				was := identities(t, kind, path)[0]
				for range 200 {
					testutil.FailErr(t, name, replace(path, create))
					for _, now := range identities(t, kind, path) {
						if now == was || fspath.SameEntryAcrossRestart(was, now) || fspath.SameIncarnation(was, now) {
							t.Fatalf("a replacement kept identity %q (now %q)", was, now)
						}
					}
					was = identities(t, kind, path)[0]
				}
			})
		}
	}
}

func TestRecordedIdentitiesCompareByWhatTheyProve(t *testing.T) {
	const handle, volume, birth, bare = "1:77:h1:00ff", "1:77:v:aa", "1:77:1700000000:5", "1:77"
	for _, c := range []struct {
		recorded, current string
		same, incarnation bool
	}{
		{handle, "2:77:h1:00ff", true, true},
		{handle, "1:77:h1:00aa", false, false},
		{handle, "1:78:h1:00ff", false, false},
		{handle, bare, false, false},
		{volume, "2:77:v:aa", true, true},
		{volume, "1:77:v:bb", false, false},
		{volume, birth, false, false},
		{birth, "2:77:1700000000:5", true, true},
		{birth, "1:77:1700000001:5", false, false},
		{birth, volume, true, true},
		{birth, handle, false, false},
		{bare, "2:77", true, false},
		{bare, volume, false, false},
		{"1:77:0:0", "1:77:0:0", true, false},
		{"100:10:20:30:40", "200:10:20:30:40", true, true},
		{"100:10:20:30:40", "100:10:20:30:41", false, false},
		{"100:10:20:0:0", "200:10:20:0:0", true, false},
		{"100:10:20:0:0", "100:10:20:30:40", false, false},
		{"", "", false, false},
		{"", handle, false, false},
		{handle, "", false, false},
	} {
		if got := fspath.SameEntryAcrossRestart(c.recorded, c.current); got != c.same {
			t.Errorf("SameEntryAcrossRestart(%q, %q) = %v", c.recorded, c.current, got)
		}
		if got := fspath.SameIncarnation(c.recorded, c.current); got != c.incarnation {
			t.Errorf("SameIncarnation(%q, %q) = %v", c.recorded, c.current, got)
		}
	}
}
