//go:build linux

package linuxsandbox

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A file hidden by its name yields nothing by any call that would read it or
// give it another name. Folders of that name, files beside it, an approved
// file and writing are not held.
func TestPerformerHoldsFilesHiddenByName(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	for _, dir := range []string{"deep/new", "approved", "folder/.env"} {
		testutil.FailErr(t, "folder", os.MkdirAll(filepath.Join(root, dir), 0o700))
	}
	for _, file := range []string{".env", "deep/.env", "approved/.env", "folder/.env/notes", "notes"} {
		testutil.FailErr(t, "file", os.WriteFile(filepath.Join(root, file), []byte("x"), 0o600))
	}
	testutil.FailErr(t, "link", os.Symlink("deep/.env", filepath.Join(root, "alias")))
	client := startTestPerformer(t, Filesystem{WriteRoots: []string{root}, HiddenNames: HiddenNames{
		Below: []string{root}, Patterns: []string{`/\.env$`}, Open: []string{filepath.Join(root, "approved", ".env")},
	}})
	dir := openDirFD(t, root)
	for _, tc := range []struct {
		name string
		call pathCall
		held bool
	}{
		{"read", pathCall{Op: callOpen, Path: ".env"}, true},
		{"read by absolute path", pathCall{Op: callOpen, Path: filepath.Join(root, "deep/.env")}, true},
		{"read through a link", pathCall{Op: callOpen, Path: "alias"}, true},
		{"read and write", pathCall{Op: callOpen, Path: ".env", Flags: unix.O_RDWR}, true},
		{"read or create", pathCall{Op: callOpen, Path: ".env", Flags: unix.O_CREAT}, true},
		{"create to read", pathCall{Op: callOpen, Path: "deep/new/.env", Flags: unix.O_RDWR | unix.O_CREAT}, true},
		{"move", pathCall{Op: callRename, Path: ".env", NewPath: "other"}, true},
		{"move over it", pathCall{Op: callRename, Path: "notes", NewPath: ".env", Flags: unix.RENAME_EXCHANGE}, true},
		{"hard link", pathCall{Op: callLink, Path: ".env", NewPath: "other"}, true},
		{"hard link through a link", pathCall{Op: callLink, Path: "alias", NewPath: "other", Flags: unix.AT_SYMLINK_FOLLOW}, true},
		{"write", pathCall{Op: callOpen, Path: ".env", Flags: unix.O_WRONLY}, false},
		{"approved file", pathCall{Op: callOpen, Path: "approved/.env"}, false},
		{"folder of that name", pathCall{Op: callOpen, Path: "folder/.env", Flags: unix.O_DIRECTORY}, false},
		{"file in a folder of that name", pathCall{Op: callOpen, Path: "folder/.env/notes"}, false},
		{"file beside", pathCall{Op: callOpen, Path: "notes"}, false},
	} {
		dirs := []int{dir}
		if tc.call.Op == callRename || tc.call.Op == callLink {
			dirs = append(dirs, dir)
		}
		if filepath.IsAbs(tc.call.Path) {
			tc.call.Absolute, dirs = 1, nil
		}
		tc.call.Dirs = len(dirs)
		result, opened, err := client.call(tc.call, dirs)
		testutil.FailErr(t, tc.name, err)
		if opened >= 0 {
			_ = unix.Close(opened)
		}
		if held := result.Refusal != nil; held != tc.held || !held && result.Errno != 0 {
			t.Errorf("%s: errno %v, refusal %+v, want held %v", tc.name, unix.Errno(result.Errno), result.Refusal, tc.held)
		}
	}
}
