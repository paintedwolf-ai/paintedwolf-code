//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

func digestOf(text string) string {
	digest := sha256.Sum256([]byte(text))
	return hex.EncodeToString(digest[:])
}

func savedByRename(t *testing.T, path, content string) {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	testutil.FailErr(t, "write the other program's file", os.WriteFile(other, []byte(content), 0o600))
	testutil.FailErr(t, "save it", os.Rename(other, path))
}

func savedInPlace(t *testing.T, path, content string) {
	t.Helper()
	testutil.FailErr(t, "save in place", os.WriteFile(path, []byte(content), 0o600))
}

func holdsAlone(t *testing.T, path, want string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	testutil.FailErr(t, "list folder", err)
	body, err := os.ReadFile(path)
	if err != nil || string(body) != want || len(entries) != 1 {
		t.Fatalf("file = %q, %v, folder holds %v, want %q alone", body, err, entries, want)
	}
}

// Every way to take a name after a comparison leaves what another program saved
// since then, however it was saved.
func TestANameIsTakenOnlyFromWhatWasCompared(t *testing.T) {
	t.Parallel()
	conflict := errors.New("conflict")
	const file, folder, free = "file", "folder", "free name"
	compare := func(before string, save func()) func(Target) error {
		return func(target Target) error {
			defer save()
			now := free
			if info, err := target.Lstat(); err == nil && info.IsDir() {
				now = folder
			} else if err == nil && info.Mode().IsRegular() && info.Size() == int64(len("before")) {
				now = file
			} else if err == nil {
				return conflict
			}
			if now != before {
				return conflict
			}
			return nil
		}
	}
	type attempt func(t *testing.T, path, before string, save func()) error
	child := func(act func(*os.Root, string, Occupant) error) attempt {
		return func(t *testing.T, path, before string, save func()) error {
			root, err := os.OpenRoot(filepath.Dir(path))
			testutil.FailErr(t, "open folder", err)
			defer func() { _ = root.Close() }()
			testutil.FailErr(t, "stage", root.WriteFile("staged", []byte("ours"), 0o600))
			defer func() { _ = root.Remove("staged") }()
			was := Occupant{}
			switch before {
			case file:
				was = Occupant{Exists: true, SHA256: digestOf("before")}
			case folder:
				info, err := root.Lstat(filepath.Base(path))
				testutil.FailErr(t, "look at the folder", err)
				was = Occupant{Exists: true, Type: info.Mode().Type()}
			}
			save()
			return act(root, filepath.Base(path), was)
		}
	}
	ways := map[string]attempt{
		"replace": func(_ *testing.T, path, before string, save func()) error {
			check := compare(before, save)
			_, err := Replace(ReplaceRequest{Location: PathLocation(path), Source: strings.NewReader("ours"), Mode: 0o600,
				BeforeCommit: func(target Target, _ Result) error { return check(target) }})
			return err
		},
		"link": func(_ *testing.T, path, before string, save func()) error {
			_, err := Link(LinkRequest{Location: PathLocation(path), Target: "elsewhere", Replace: true, BeforeCommit: compare(before, save)})
			return err
		},
		"hard link": func(t *testing.T, path, before string, save func()) error {
			src := filepath.Join(filepath.Dir(path), "hardlink-source")
			testutil.FailErr(t, "seed hardlink source", os.WriteFile(src, []byte("ours"), 0o600))
			defer func() { _ = os.Remove(src) }()
			return HardLink(HardLinkRequest{Source: PathLocation(src), Location: PathLocation(path), Replace: true, BeforeCommit: compare(before, save)})
		},
		"replace child": child(func(root *os.Root, name string, was Occupant) error { return ReplaceChild(root, "staged", name, was) }),
		"remove child":  child(func(root *os.Root, name string, was Occupant) error { return RemoveChild(root, "aside", name, was) }),
	}
	for way, act := range ways {
		for saving, save := range map[string]func(*testing.T, string, string){"renamed over": savedByRename, "written in place": savedInPlace} {
			for _, before := range []string{file, folder, free} {
				if before == free && way == "remove child" {
					continue
				}
				t.Run(way+", "+saving+", "+before, func(t *testing.T) {
					t.Parallel()
					path := filepath.Join(t.TempDir(), "document.txt")
					switch before {
					case file:
						savedInPlace(t, path, "before")
					case folder:
						testutil.FailErr(t, "create folder", os.Mkdir(path, 0o700))
					}
					saved := false
					err := act(t, path, before, func() {
						if !saved {
							saved = true
							if before == folder {
								testutil.FailErr(t, "take the folder away", os.Remove(path))
							}
							save(t, path, "theirs, newer")
						}
					})
					if !errors.Is(err, conflict) && !errors.Is(err, ErrPredicateChanged) {
						t.Fatalf("error = %v, want a conflict", err)
					}
					holdsAlone(t, path, "theirs, newer")
				})
			}
		}
	}
}

// While a newer save goes back to its name, the last save of all is the one that
// ends up there.
func TestTheLastSaveIsPutBack(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		meanwhile func(*testing.T, string, string)
		want      string
		stagedOut bool
	}{
		"nothing more":        {want: "theirs"},
		"renamed over ours":   {meanwhile: savedByRename, want: "last", stagedOut: true},
		"written into ours":   {meanwhile: savedInPlace, want: "last", stagedOut: true},
		"ours was taken away": {meanwhile: func(t *testing.T, path, _ string) { testutil.FailErr(t, "remove", os.Remove(path)) }, want: "theirs", stagedOut: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "document.txt")
			savedInPlace(t, path, "ours")
			savedInPlace(t, filepath.Join(filepath.Dir(path), "staged"), "theirs")
			root, err := os.OpenRoot(filepath.Dir(path))
			testutil.FailErr(t, "open folder", err)
			defer func() { _ = root.Close() }()
			testutil.FailErr(t, "put back", withHeldChild(root, filepath.Base(path), func(parent *openedParent) error {
				ours, err := stampAt(parent.fd, parent.name)
				if err != nil {
					return err
				}
				if tc.meanwhile != nil {
					tc.meanwhile(t, path, "last")
				}
				if err := putBack(parent, "staged", ours); errors.Is(err, errStagedGone) != tc.stagedOut || err != nil && !tc.stagedOut {
					t.Errorf("put back = %v", err)
				}
				return nil
			}))
			if !tc.stagedOut {
				testutil.FailErr(t, "take ours away", root.Remove("staged"))
			}
			holdsAlone(t, path, tc.want)
		})
	}
}

// When a return to the name ends in an error, a version that only the staged
// name holds is kept, and another copy of the host's own content is not.
func TestOnlyAnotherProgramsVersionIsKeptAside(t *testing.T) {
	t.Parallel()
	failed := errors.New("the disk failed")
	for _, beside := range []string{"", "ours", "theirs"} {
		for _, atName := range []string{"", "ours", "last"} {
			t.Run(beside+" beside "+atName, func(t *testing.T) {
				t.Parallel()
				folder := t.TempDir()
				ours := filepath.Join(folder, "ours")
				savedInPlace(t, ours, "ours")
				for name, holds := range map[string]string{"staged": beside, "document.txt": atName} {
					switch path := filepath.Join(folder, name); holds {
					case "":
					case "ours":
						testutil.FailErr(t, "link our content", os.Link(ours, path))
					default:
						savedInPlace(t, path, holds)
					}
				}
				root, err := os.OpenRoot(folder)
				testutil.FailErr(t, "open folder", err)
				defer func() { _ = root.Close() }()
				testutil.FailErr(t, "look", withHeldChild(root, "document.txt", func(parent *openedParent) error {
					stamp, err := stampAt(parent.fd, "ours")
					if err != nil {
						return err
					}
					err = keptAside(parent, "staged", stamp, failed)
					if !errors.Is(err, failed) || errors.Is(err, errKeptAside) != (beside == "theirs") {
						t.Errorf("error = %v", err)
					}
					return nil
				}))
			})
		}
	}
}

// On volumes without atomic exchange, a save made just before the replacement or
// while the old entry is set aside must stay and never be overwritten.
func TestReplacementWithoutAtomicExchangeKeepsLastMomentSave(t *testing.T) {
	origExchange := renameExchange
	renameExchange = func(int, string, int, string) error { return unix.ENOTSUP }
	t.Cleanup(func() {
		renameExchange = origExchange
		onExchangeFallbackAside = nil
	})

	for _, tc := range []struct {
		name       string
		saveBefore bool
		saveAside  bool
		want       string
	}{
		{name: "no concurrent save replaces cleanly", want: "ours"},
		{name: "saved just before fallback", saveBefore: true, want: "theirs"},
		{name: "saved while old entry is set aside", saveAside: true, want: "theirs"},
		{name: "saved before and again while set aside", saveBefore: true, saveAside: true, want: "newest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folder := t.TempDir()
			path := filepath.Join(folder, "document.txt")
			savedInPlace(t, path, "before")
			root, err := os.OpenRoot(folder)
			testutil.FailErr(t, "open folder", err)
			defer func() { _ = root.Close() }()
			testutil.FailErr(t, "stage", root.WriteFile("staged", []byte("ours"), 0o600))
			defer func() { _ = root.Remove("staged") }()

			if tc.saveBefore {
				savedByRename(t, path, "theirs")
			}
			onExchangeFallbackAside = nil
			if tc.saveAside {
				content := "theirs"
				if tc.saveBefore {
					content = "newest"
				}
				onExchangeFallbackAside = func() {
					savedByRename(t, path, content)
				}
			}
			err = ReplaceChild(root, "staged", "document.txt", Occupant{Exists: true, SHA256: digestOf("before")})
			if tc.want == "ours" {
				testutil.FailErr(t, "replace without swap", err)
			} else if !errors.Is(err, ErrPredicateChanged) {
				t.Fatalf("ReplaceChild = %v, want ErrPredicateChanged", err)
			}
			_ = root.Remove("staged")
			holdsAlone(t, path, tc.want)
		})
	}
}

// When the new text has landed and only unlinking the aside earlier version
// fails, Replace reports the save as done and names the remainder path.
func TestExchangeWithoutSwapReportsRemainderWhenLastUnlinkFails(t *testing.T) {
	origExchange := renameExchange
	origUnlink := unlinkAside
	renameExchange = func(int, string, int, string) error { return unix.ENOTSUP }
	unlinkAside = func(int, string) error { return unix.EPERM }
	t.Cleanup(func() {
		renameExchange = origExchange
		unlinkAside = origUnlink
	})

	folder := t.TempDir()
	path := filepath.Join(folder, "document.txt")
	savedInPlace(t, path, "before")

	res, err := Replace(ReplaceRequest{
		Location:     Location{Root: folder, Rel: "document.txt"},
		Source:       strings.NewReader("after"),
		Mode:         0o600,
		BeforeCommit: func(Target, Result) error { return nil },
	})
	testutil.FailErr(t, "Replace should succeed when text landed and only final unlink failed", err)
	if !res.Publication.Committed() {
		t.Fatalf("Publication = %v, want committed", res.Publication)
	}
	if res.Remainder == "" {
		t.Fatal("expected Remainder to name the unremoved earlier version")
	}
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read destination", err)
	if string(raw) != "after" {
		t.Fatalf("destination = %q, want %q", string(raw), "after")
	}
	asideRaw, err := os.ReadFile(res.Remainder)
	testutil.FailErr(t, "read remainder", err)
	if string(asideRaw) != "before" {
		t.Fatalf("remainder %s = %q, want %q", res.Remainder, string(asideRaw), "before")
	}
}
