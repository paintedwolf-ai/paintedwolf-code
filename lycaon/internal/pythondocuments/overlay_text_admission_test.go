package pythondocuments

import (
	"testing"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// closedStore keeps the text of one file from the program.
type closedStore struct {
	DocumentStore
	closed string
}

func (s *closedStore) AdmitText(target pythonruntime.CanonicalTarget) pythonruntime.Errno {
	if cleanRelPath(target.RelPath) == s.closed {
		return pythonruntime.ErrnoEACCES
	}
	return pythonruntime.ErrnoSuccess
}

// A closed file gives the program no text under any name. A write that keeps
// none of its text goes on to the review.
func TestAProgramGetsNoTextOfAClosedFile(t *testing.T) {
	t.Parallel()
	const read, write = pythonruntime.OpenRead, pythonruntime.OpenWrite
	for name, tc := range map[string]struct {
		flags           pythonruntime.OpenFlags
		renamed, opened bool
	}{
		"read":               {flags: read},
		"read and write":     {flags: read | write},
		"read after rename":  {flags: read, renamed: true},
		"write new text":     {flags: write | pythonruntime.OpenTruncate, opened: true},
		"write after rename": {flags: write | pythonruntime.OpenTruncate, renamed: true, opened: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			docs := NewMemoryDocumentStore()
			docs.SetSaved("ws", "", "closed.txt", []byte("kept"), 0o600)
			a := NewOverlayAdapter(OverlayConfig{
				ExecutionID: "text-admission",
				Store:       &closedStore{DocumentStore: docs, closed: "closed.txt"},
				Roots:       []RootSpec{{ID: "ws", Label: "workspace", GuestPath: "/workspace", Default: true}},
			})
			path := "/workspace/closed.txt"
			if tc.renamed {
				if errno := a.Rename(t.Context(), path, "/workspace/other.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename: %v", errno)
				}
				path = "/workspace/other.txt"
			}
			file, errno := a.Open(t.Context(), pythonruntime.OpenRequest{Path: path, Flags: tc.flags})
			if errno == pythonruntime.ErrnoSuccess {
				_ = file.Close()
			}
			if want := pythonruntime.ErrnoEACCES; !tc.opened && errno != want || tc.opened && errno != pythonruntime.ErrnoSuccess {
				t.Errorf("open gave %v, want it opened: %v", errno, tc.opened)
			}
		})
	}
}
