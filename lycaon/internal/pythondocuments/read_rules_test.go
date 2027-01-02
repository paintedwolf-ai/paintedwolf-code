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

// Moving a folder does not show the names that its own listing left out. What
// the program changed or named itself stays in view.
func TestAMovedFolderKeepsItsHiddenNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(*testing.T, *OverlayAdapter, func(string) string)
		want []string
	}{
		{"moved", nil, []string{"free"}},
		{"moved again", func(t *testing.T, a *OverlayAdapter, at func(string) string) {
			wantSuccess(t, a.Rename(t.Context(), at("moved"), at("folder")))
			wantSuccess(t, a.Rename(t.Context(), at("folder"), at("moved")))
		}, []string{"free"}},
		{"read there", func(t *testing.T, a *OverlayAdapter, at func(string) string) {
			if _, errno := a.Open(t.Context(), pythonruntime.OpenRequest{Path: at("moved/held"), Flags: pythonruntime.OpenRead}); errno != pythonruntime.ErrnoEACCES {
				t.Fatalf("open: %v", errno)
			}
		}, []string{"free"}},
		{"written there", func(t *testing.T, a *OverlayAdapter, at func(string) string) {
			file, errno := a.Open(t.Context(), pythonruntime.OpenRequest{Path: at("moved/held"), Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate})
			wantSuccess(t, errno)
			wantSuccess(t, file.Close())
		}, []string{"free", "held"}},
		{"renamed there", func(t *testing.T, a *OverlayAdapter, at func(string) string) {
			wantSuccess(t, a.Rename(t.Context(), at("moved/held"), at("moved/named")))
		}, []string{"free", "named"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			at := func(name string) string { return filepath.Join(dir, name) }
			testutil.FailErr(t, "create folder", os.Mkdir(at("folder"), 0o755))
			for _, name := range []string{"folder/held", "folder/free"} {
				testutil.FailErr(t, "write file", os.WriteFile(at(name), []byte("text\n"), 0o600))
			}
			overlay := NewOverlayAdapter(OverlayConfig{
				Store:     NewHostDocumentStore([]HostRootConfig{{ID: "root", Dir: dir}}, nil, nil),
				Roots:     []RootSpec{{ID: "root", GuestPath: dir, Default: true}},
				ReadRules: &heldFiles{held: at("folder/held")},
			})
			defer overlay.Close()
			wantSuccess(t, overlay.Rename(t.Context(), at("folder"), at("moved")))
			if tc.do != nil {
				tc.do(t, overlay, at)
			}
			entries, errno := overlay.ReadDir(t.Context(), at("moved"))
			wantSuccess(t, errno)
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name)
			}
			if !slices.Equal(names, tc.want) {
				t.Errorf("the moved folder lists %v, want %v", names, tc.want)
			}
		})
	}
}

func wantSuccess(t *testing.T, errno pythonruntime.Errno) {
	t.Helper()
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("errno = %v", errno)
	}
}
