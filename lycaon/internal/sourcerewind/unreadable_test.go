package sourcerewind

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// A path that cannot be read is neither changed nor occupied; one that can be
// read is named for what it holds.
func TestAnUnreadablePathIsNotCalledChanged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	text := []byte("kept")
	content := sourceledger.RestorableVersion{Path: "dir/a.txt", State: api.SourceVersionStateContent, SHA256: textfile.SHA256(text), Content: text}
	absent := sourceledger.RestorableVersion{Path: "dir/a.txt", State: api.SourceVersionStateAbsent}
	for _, tc := range []struct {
		name, locked, holds, want string
		state                     sourceledger.RestorableVersion
	}{
		{"locked file", "dir/a.txt", "kept", "file_unreadable", content},
		{"locked folder", "dir", "kept", "file_unreadable", content},
		{"destination in a locked folder", "dir", "kept", "file_unreadable", absent},
		{"changed file", "", "other", "otherwise", content},
		{"occupied destination", "", "other", "otherwise", absent},
		{"file as recorded", "", "kept", "", content},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "mkdir", os.Mkdir(filepath.Join(root, "dir"), 0o750))
			testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "dir", "a.txt"), []byte(tc.holds), 0o640))
			if tc.locked != "" {
				path := filepath.Join(root, filepath.FromSlash(tc.locked))
				testutil.FailErr(t, "lock", os.Chmod(path, 0))
				t.Cleanup(func() { _ = os.Chmod(path, 0o750) })
			}
			got := ""
			if err := endpoint(root, tc.state).Check(); err != nil {
				got = pathIssue(err, "otherwise")
			}
			if got != tc.want {
				t.Fatalf("issue = %q, want %q", got, tc.want)
			}
		})
	}
}
