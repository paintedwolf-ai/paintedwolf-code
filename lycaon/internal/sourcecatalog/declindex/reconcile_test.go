package declindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// recordingExtractor reports every file whose bytes it was asked to read. Its
// outcome is written in the file, so a test can tell the expected work and
// facts from the tree alone.
type recordingExtractor struct {
	mu   sync.Mutex
	read []string
}

func (*recordingExtractor) ParserVersion() string { return "v" }

func (*recordingExtractor) Provides(context.Context, string, []byte) bool { return true }

func (e *recordingExtractor) ExtractDeclarations(_ context.Context, rel string, content []byte) DeclarationExtraction {
	e.mu.Lock()
	e.read = append(e.read, rel)
	e.mu.Unlock()
	switch text := string(content); {
	case strings.HasPrefix(text, "broken"):
		out := DeclarationExtraction{Supported: true, Err: errors.New("broken"), Final: true}
		for _, name := range strings.Fields(text)[1:] {
			out.Declarations = append(out.Declarations, ExtractedDeclaration{Name: name, Kind: "function", Line: 1})
		}
		return out
	case strings.HasPrefix(text, "retry"):
		return DeclarationExtraction{Supported: true, Err: errors.New("out of time")}
	default:
		return DeclarationExtraction{Supported: true, Declarations: []ExtractedDeclaration{{Name: strings.TrimSpace(text), Kind: "function", Line: 1}}}
	}
}

// Reconciling reads exactly the files whose answer could have changed, and
// the revision advances exactly when an answer did change, whether the
// earlier answer was declarations, a parse error or a size refusal.
func TestReconcileWorkAndRevisionFollowRealChange(t *testing.T) {
	big := strings.Repeat("x", int(MaxFileBytes)+1)
	contents := map[string]string{"ok.go": "Alpha", "broken.go": "broken one", "hopeless.go": "broken", "retry.go": "retry", "big.go": big}
	for _, step := range []struct {
		name    string
		write   map[string]string // replaces content
		reads   []string
		changed bool
	}{
		{"nothing", nil, []string{"retry.go"}, false},
		{"error rewritten with the same bytes", map[string]string{"hopeless.go": "broken"}, []string{"hopeless.go", "retry.go"}, false},
		{"broken file gains a new file revision", map[string]string{"broken.go": "broken one"}, []string{"broken.go", "retry.go"}, true},
		{"declarations gain a new file revision", map[string]string{"ok.go": "Alpha"}, []string{"ok.go", "retry.go"}, true},
		{"error fixed", map[string]string{"broken.go": "Beta"}, []string{"broken.go", "retry.go"}, true},
		{"oversized shrinks", map[string]string{"big.go": "Gamma"}, []string{"big.go", "retry.go"}, true},
		{"declarations break", map[string]string{"ok.go": "broken now"}, []string{"ok.go", "retry.go"}, true},
		{"grows too large", map[string]string{"ok.go": big + "y"}, []string{"ok.go", "retry.go"}, true},
	} {
		// A second manager over the same database is a restarted process.
		for _, restart := range []bool{false, true} {
			name := step.name
			if restart {
				name += " after a restart"
			}
			t.Run(name, func(t *testing.T) {
				root, dir := t.TempDir(), t.TempDir()
				write := func(files map[string]string, modified time.Time) {
					for rel, text := range files {
						file := filepath.Join(root, rel)
						testutil.FailErr(t, "write "+rel, os.WriteFile(file, []byte(text), 0o600))
						testutil.FailErr(t, "date "+rel, os.Chtimes(file, modified, modified))
					}
				}
				write(contents, time.Unix(1, 0))
				host := Host{DirPath: func() (string, error) { return dir, nil }}
				mgr, ext := NewManager(host), &recordingExtractor{}
				enumerate := func() DeclarationResult {
					ext.read = nil
					res, err := mgr.Enumerate(t.Context(), "k", Query{ProjectID: "p", RootID: "r", RootPath: root, Extractor: ext})
					testutil.FailErr(t, "enumerate", err)
					slices.Sort(ext.read)
					return res
				}
				invalidate := func() {
					mgr.Invalidate(func(string) ([]string, bool) { return nil, true })
				}
				first := enumerate()
				// A reported change that changed nothing advances nothing.
				for range 3 {
					invalidate()
					enumerate()
				}
				if restart {
					mgr.Clear(t.Context())
					mgr = NewManager(host)
					_, err := mgr.StoreFor(t.Context(), Tree{Key: "k", ProjectID: "p", RootID: "r", RootPath: root})
					testutil.FailErr(t, "reopen store", err)
				}
				write(step.write, time.Unix(2, 0))
				invalidate()
				got := enumerate()
				if !slices.Equal(ext.read, step.reads) {
					t.Errorf("read %v, want %v", ext.read, step.reads)
				}
				if (got.Revision != first.Revision) != step.changed {
					t.Errorf("revision %d after %d, want a change: %v", got.Revision, first.Revision, step.changed)
				}
				fresh := NewManager(Host{DirPath: func() (string, error) { return t.TempDir(), nil }})
				want, err := fresh.Enumerate(t.Context(), "k", Query{ProjectID: "p", RootID: "r", RootPath: root, Extractor: ext})
				testutil.FailErr(t, "enumerate from nothing", err)
				names := func(res DeclarationResult) (out []string) {
					for _, row := range res.Rows {
						out = append(out, row.Path+" "+row.Name)
					}
					for _, e := range res.Errors {
						out = append(out, e.Path+" "+e.Error)
					}
					slices.Sort(out)
					return out
				}
				if !slices.Equal(names(got), names(want)) {
					t.Errorf("reconciled to %v, a fresh index has %v", names(got), names(want))
				}
			})
		}
	}
}
