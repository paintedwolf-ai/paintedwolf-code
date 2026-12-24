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

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func saveByRename(t *testing.T, path, content string) {
	t.Helper()
	testutil.FailErr(t, "write the other program's file", os.WriteFile(path+".other", []byte(content), 0o600))
	testutil.FailErr(t, "save it", os.Rename(path+".other", path))
}

func saveInPlace(t *testing.T, path, content string) {
	t.Helper()
	testutil.FailErr(t, "save in place", os.WriteFile(path, []byte(content), 0o600))
}

// saveUnnoticed keeps the length and sets the time back.
func saveUnnoticed(t *testing.T, path, _ string) {
	t.Helper()
	info, err := os.Lstat(path)
	testutil.FailErr(t, "look at file", err)
	saveInPlace(t, path, "theirs")
	testutil.FailErr(t, "set the time back", os.Chtimes(path, info.ModTime(), info.ModTime()))
}

// replaceDocument replaces "before" with "ours" after a comparison and runs hook at every stage.
func replaceDocument(t *testing.T, target string, hook func(stage) error) (Result, error) {
	t.Helper()
	return replace(ReplaceRequest{
		Exchange: "write 1", Location: PathLocation(target), Source: strings.NewReader("ours"), Mode: 0o644, PreserveMode: true,
		BeforeCommit: func(current Target, _ Result) error {
			file, err := current.Open()
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			return file.Close()
		},
	}, hook)
}

func assertFolderHolds(t *testing.T, target, want string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(target))
	testutil.FailErr(t, "list folder", err)
	if want == "" {
		if len(entries) != 0 {
			t.Fatalf("folder holds %v", entries)
		}
		return
	}
	if body, err := os.ReadFile(target); err != nil || string(body) != want || len(entries) != 1 {
		t.Fatalf("file = %q, %v, folder holds %v, want %q alone", body, err, entries, want)
	}
}

// Whatever another program saves after the comparison, its last save stands in the end.
func TestReplaceKeepsWhatIsSavedAfterTheComparison(t *testing.T) {
	remove := func(t *testing.T, path, _ string) { testutil.FailErr(t, "remove", os.Remove(path)) }
	for _, tc := range []struct {
		name                             string
		absent                           bool
		compared, exchanged, puttingBack func(*testing.T, string, string)
		want                             string
	}{
		{name: "renamed over", compared: saveByRename, want: "compared"},
		{name: "written in place", compared: saveInPlace, want: "compared"},
		{name: "same length and time", compared: saveUnnoticed, want: "theirs"},
		{name: "saved again over ours", compared: saveByRename, exchanged: saveByRename, want: "exchanged"},
		{name: "written into ours", compared: saveByRename, exchanged: saveInPlace, want: "exchanged"},
		{name: "saved while put back", compared: saveByRename, exchanged: saveInPlace, puttingBack: saveByRename, want: "puttingBack"},
		{name: "ours removed", compared: saveByRename, exchanged: remove, want: "compared"},
		{name: "removed", compared: remove},
		{name: "created", absent: true, compared: saveByRename, want: "compared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "document.txt")
			if !tc.absent {
				saveInPlace(t, target, "before")
			}
			steps := map[stage]func(*testing.T, string, string){stageValidated: tc.compared, stageExchanged: tc.exchanged, stagePuttingBack: tc.puttingBack}
			names := map[stage]string{stageValidated: "compared", stageExchanged: "exchanged", stagePuttingBack: "puttingBack"}
			result, err := replaceDocument(t, target, func(at stage) error {
				if step := steps[at]; step != nil {
					steps[at] = nil
					step(t, target, names[at])
				}
				return nil
			})
			if !errors.Is(err, ErrPredicateChanged) || result.Publication != PublicationNotCommitted {
				t.Fatalf("replacement = %v, %v", result.Publication, err)
			}
			assertFolderHolds(t, target, tc.want)
		})
	}
}

func TestReplaceSeesASaveDuringTheComparison(t *testing.T) {
	target := filepath.Join(t.TempDir(), "document.txt")
	saveInPlace(t, target, "before")
	_, err := Replace(ReplaceRequest{Location: PathLocation(target), Source: strings.NewReader("ours"), Mode: 0o600,
		BeforeCommit: func(Target, Result) error { saveByRename(t, target, "theirs"); return nil }})
	if !errors.Is(err, ErrPredicateChanged) {
		t.Fatalf("replacement = %v", err)
	}
	assertFolderHolds(t, target, "theirs")
}

// A failure while another program's save is set aside leaves it there and names it.
func TestReplaceNeverRemovesASaveItCouldNotPutBack(t *testing.T) {
	for _, at := range []stage{stageExchanged, stagePuttingBack} {
		t.Run(string(at), func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "document.txt")
			saveInPlace(t, target, "before")
			result, err := replaceDocument(t, target, func(now stage) error {
				if now == stageValidated {
					saveByRename(t, target, "theirs")
				}
				if now == at {
					return errors.New("fault")
				}
				return nil
			})
			staged, globErr := filepath.Glob(filepath.Join(filepath.Dir(target), ".document.txt.*.displaced"))
			testutil.FailErr(t, "find staged file", globErr)
			if err == nil || !result.Publication.Committed() || len(staged) != 1 || !strings.Contains(err.Error(), staged[0]) {
				t.Fatalf("replacement = %v, %v, staged %v", result.Publication, err, staged)
			}
			if body, err := os.ReadFile(staged[0]); err != nil || string(body) != "theirs" {
				t.Fatalf("kept file = %q, %v", body, err)
			}
		})
	}
}

// A compared replacement gives the new file what an uncompared one gives it, and
// leaves the replaced file to its other names.
func TestComparedReplacementLeavesTheSameFile(t *testing.T) {
	type outcome struct {
		mode, uid, gid, links uint32
		attributes            string
	}
	outcomes := map[bool]outcome{}
	for _, compared := range []bool{false, true} {
		target := filepath.Join(t.TempDir(), "document.txt")
		saveInPlace(t, target, "before")
		testutil.FailErr(t, "set mode", os.Chmod(target, 0o640))
		testutil.FailErr(t, "set attribute", unix.Setxattr(target, "user.note", []byte("old"), 0))
		linked := filepath.Join(t.TempDir(), "linked.txt")
		testutil.FailErr(t, "link", os.Link(target, linked))
		req := ReplaceRequest{Location: PathLocation(target), Source: strings.NewReader("ours"), Mode: 0o600, PreserveMode: true}
		if compared {
			req.BeforeCommit = func(Target, Result) error { return nil }
		}
		result, err := Replace(req)
		if err != nil || result.Publication != PublicationVerified {
			t.Fatalf("replacement = %v, %v", result.Publication, err)
		}
		assertFolderHolds(t, target, "ours")
		if body, err := os.ReadFile(linked); err != nil || string(body) != "before" {
			t.Fatalf("other name of the replaced file = %q, %v", body, err)
		}
		var stat unix.Stat_t
		testutil.FailErr(t, "stat", unix.Lstat(target, &stat))
		names := make([]byte, 1<<10)
		size, err := unix.Listxattr(target, names)
		testutil.FailErr(t, "list attributes", err)
		outcomes[compared] = outcome{uint32(stat.Mode), stat.Uid, stat.Gid, uint32(stat.Nlink), string(names[:size])}
	}
	if outcomes[true] != outcomes[false] || outcomes[true].mode&0o7777 != 0o640 {
		t.Fatalf("compared = %+v, uncompared = %+v", outcomes[true], outcomes[false])
	}
}

// Wherever a stop falls, settling the write at the next start leaves the last
// save of another program at the name, and nothing beside it.
func TestSettleExchangeAfterAStopAtAnyStep(t *testing.T) {
	for _, tc := range []struct {
		name     string
		at       stage
		compared func(*testing.T, string, string)
		after    func(*testing.T, string, string)
		want     string
		aside    bool
	}{
		{name: "before the exchange", at: stageValidated, want: "before"},
		{name: "after the exchange", at: stageExchanged, want: "ours"},
		{name: "a save came out", at: stageExchanged, compared: saveByRename, want: "compared"},
		{name: "a save goes back", at: stagePuttingBack, compared: saveByRename, want: "compared"},
		{name: "finished", at: stageRenamed, want: "ours"},
		{name: "a newer save stands there", at: stageExchanged, compared: saveByRename, after: saveByRename, want: "after", aside: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "document.txt")
			saveInPlace(t, target, "before")
			stopped := filepath.Join(t.TempDir(), "document.txt")
			_, _ = replaceDocument(t, target, func(now stage) error {
				if now == stageValidated && tc.compared != nil {
					tc.compared(t, target, "compared")
				}
				if now == tc.at {
					testutil.FailErr(t, "copy the folder as a stop leaves it", os.CopyFS(filepath.Dir(stopped), os.DirFS(filepath.Dir(target))))
				}
				return nil
			})
			if tc.after != nil {
				tc.after(t, stopped, "after")
			}
			err := SettleExchange(PathLocation(stopped), "write 1", []string{contentDigest("ours")}, []string{contentDigest("before")})
			if errors.Is(err, errHeldAside) != tc.aside || err != nil && !tc.aside {
				t.Fatalf("settle = %v", err)
			}
			if body, err := os.ReadFile(stopped); err != nil || string(body) != tc.want {
				t.Fatalf("file = %q, %v, want %q", body, err, tc.want)
			}
			displaced, err := filepath.Glob(filepath.Join(filepath.Dir(stopped), "*.displaced"))
			testutil.FailErr(t, "find displaced files", err)
			if len(displaced) != 0 != tc.aside {
				t.Fatalf("displaced files = %v", displaced)
			}
		})
	}
}

func contentDigest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}
