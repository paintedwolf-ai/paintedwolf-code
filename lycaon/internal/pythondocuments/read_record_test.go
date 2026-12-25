package pythondocuments

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/pathreads/pathreadstest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestARecordOfReadsKnowsEveryChangeThatAltersAPythonResult(t *testing.T) {
	type operation func(context.Context, *OverlayAdapter, string) string
	read := func(ctx context.Context, a *OverlayAdapter, path string) string {
		file, errno := a.Open(ctx, pythonruntime.OpenRequest{Path: path, Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			return errno.String()
		}
		defer file.Close()
		data := make([]byte, 4096)
		n, errno := file.Read(data)
		return fmt.Sprintf("%s %s", data[:n], errno)
	}
	describe := func(info pythonruntime.StatInfo, errno pythonruntime.Errno) string {
		return fmt.Sprintf("%d %s %t %s", info.Size, info.Mode, info.IsDir, errno)
	}
	stat := func(ctx context.Context, a *OverlayAdapter, path string) string { return describe(a.Stat(ctx, path)) }
	list := func(ctx context.Context, a *OverlayAdapter, path string) string {
		entries, errno := a.ReadDir(ctx, path)
		return fmt.Sprintf("%v %s", entries, errno)
	}
	readlink := func(ctx context.Context, a *OverlayAdapter, path string) string {
		target, errno := a.Readlink(ctx, path)
		return fmt.Sprintf("%s %s", target, errno)
	}
	for _, tc := range []struct {
		name, path string
		run        operation
	}{
		{"read", "docs/a.txt", read},
		{"read a missing file", "missing.txt", read},
		{"read through a link", pathreadstest.Link, read},
		{"stat", "docs/a.txt", stat},
		{"stat through a link", pathreadstest.Link, stat},
		{"list the root", ".", list},
		{"list a folder", "docs", list},
		{"read a link", pathreadstest.Link, readlink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pathreadstest.Check(t, func(t *testing.T) (string, func(context.Context) string) {
				root := t.TempDir()
				for name, content := range pathreadstest.Files() {
					path := filepath.Join(root, filepath.FromSlash(name))
					if name[len(name)-1] == '/' {
						testutil.FailErr(t, "create folder", os.MkdirAll(path, 0o755))
						continue
					}
					testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
					testutil.FailErr(t, "write file", os.WriteFile(path, []byte(content), 0o644))
				}
				return root, func(ctx context.Context) string {
					return tc.run(ctx, NewOverlayAdapter(OverlayConfig{
						ExecutionID: "read-record",
						Store:       NewHostDocumentStore([]HostRootConfig{{ID: "root", Dir: root}}, nil, nil),
						Roots:       []RootSpec{{ID: "root", Label: "main", Default: true}},
					}), tc.path)
				}
			})
		})
	}
}
