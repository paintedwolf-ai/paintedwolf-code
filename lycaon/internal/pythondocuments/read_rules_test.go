package pythondocuments

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

type heldFiles struct {
	held     string
	reviewed [][2]string
}

func (h *heldFiles) Hides(path string) bool { return path == h.held }

func (h *heldFiles) Holds(path string) bool { return path == h.held }

func (h *heldFiles) ReviewRead(_ context.Context, named, reached string) error {
	h.reviewed = append(h.reviewed, [2]string{named, reached})
	if named == h.held || reached == h.held {
		return fs.ErrPermission
	}
	return nil
}

func TestReadRulesHoldTheFileHoweverAProgramComesToIt(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	testutil.FailErr(t, "create folder", os.Mkdir(at("folder"), 0o755))
	for _, name := range []string{"folder/held", "folder/free"} {
		testutil.FailErr(t, "write file", os.WriteFile(at(name), []byte("text\n"), 0o600))
	}
	testutil.FailErr(t, "create link", os.Symlink("folder/held", at("link")))
	open := func(name string) func(*OverlayAdapter) pythonruntime.Errno {
		return func(a *OverlayAdapter) pythonruntime.Errno {
			file, errno := a.Open(t.Context(), pythonruntime.OpenRequest{Path: at(name), Flags: pythonruntime.OpenRead})
			if errno == pythonruntime.ErrnoSuccess {
				_ = file.Close()
			}
			return errno
		}
	}
	for _, tc := range []struct {
		name string
		held string
		do   func(*OverlayAdapter) pythonruntime.Errno
		want pythonruntime.Errno
		// asked are the paths of the last question.
		asked [2]string
	}{
		{"by name", "folder/held", open("folder/held"), pythonruntime.ErrnoEACCES, [2]string{"folder/held", "folder/held"}},
		{"through a link", "folder/held", open("link"), pythonruntime.ErrnoEACCES, [2]string{"link", "folder/held"}},
		{"through a held link", "link", open("link"), pythonruntime.ErrnoEACCES, [2]string{"link", "folder/held"}},
		{"beside it", "folder/held", open("folder/free"), pythonruntime.ErrnoSuccess, [2]string{"folder/free", "folder/free"}},
		{"after it was moved", "folder/held", func(a *OverlayAdapter) pythonruntime.Errno {
			if errno := a.Rename(t.Context(), at("folder/held"), at("moved")); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename: %v", errno)
			}
			return open("moved")(a)
		}, pythonruntime.ErrnoEACCES, [2]string{"moved", "folder/held"}},
		{"the folder is not empty", "folder/held", func(a *OverlayAdapter) pythonruntime.Errno {
			if errno := a.Unlink(t.Context(), at("folder/free")); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("unlink: %v", errno)
			}
			return a.Rmdir(t.Context(), at("folder"))
		}, pythonruntime.ErrnoEEXIST, [2]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := &heldFiles{held: at(tc.held)}
			overlay := NewOverlayAdapter(OverlayConfig{
				Store:     NewHostDocumentStore([]HostRootConfig{{ID: "root", Dir: dir}}, nil, nil),
				Roots:     []RootSpec{{ID: "root", GuestPath: dir, Default: true}},
				ReadRules: rules,
			})
			defer overlay.Close()
			if got := tc.do(overlay); got != tc.want {
				t.Errorf("errno = %v, want %v", got, tc.want)
			}
			var asked [2]string
			if len(rules.reviewed) > 0 {
				asked = rules.reviewed[len(rules.reviewed)-1]
			}
			want := tc.asked
			for i := range want {
				if want[i] != "" {
					want[i] = at(want[i])
				}
			}
			if asked != want {
				t.Errorf("asked about %v, want %v", asked, want)
			}
			entries, errno := overlay.ReadDir(t.Context(), at("folder"))
			if errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("list: %v", errno)
			}
			listed := slices.ContainsFunc(entries, func(e pythonruntime.DirEntry) bool { return e.Name == "held" })
			if hidden := tc.held == "folder/held"; listed && hidden {
				t.Error("a listing shows the held file")
			}
		})
	}
}
