package pythonruntime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

// A guest tells a file the host does not have from one it may not read and
// from one the host failed to provide.
func TestHostFilePreparationErrorsStayDistinct(t *testing.T) {
	for want, cause := range map[experimentalsys.Errno]error{
		experimentalsys.ENOENT: fmt.Errorf("version: %w", fs.ErrNotExist),
		experimentalsys.EACCES: fmt.Errorf("records: %w", fs.ErrPermission),
		experimentalsys.EIO:    errors.New("store unavailable"),
	} {
		wsFS := NewWorkspaceSysFS(WorkspaceSysFSConfig{
			Context: t.Context(), ExecutionID: "prepare", RootID: "output",
			Adapter:     newMemWorkspaceAdapter(map[string][]byte{"versions/a.txt": []byte("stale")}),
			Materialize: func(context.Context, string) error { return cause },
		})
		_, stat := wsFS.Stat("versions/a.txt")
		_, lstat := wsFS.Lstat("versions/a.txt")
		_, open := wsFS.OpenFile("versions/a.txt", experimentalsys.O_RDONLY, 0)
		if stat != want || lstat != want || open != want {
			t.Errorf("%v: stat %v, lstat %v, open %v, want %v", cause, stat, lstat, open, want)
		}
	}
}
