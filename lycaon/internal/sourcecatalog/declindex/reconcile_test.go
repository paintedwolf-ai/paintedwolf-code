package declindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// recordingExtractor reports every file whose bytes it was asked to read. Its
// outcome is written in the file, so a test can tell the expected work and
// facts from the tree alone.
type recordingExtractor struct{ read []string }

func (*recordingExtractor) ParserVersion() string { return "v" }

func (e *recordingExtractor) ExtractDeclarations(_ context.Context, rel string, content []byte) DeclarationExtraction {
	e.read = append(e.read, rel)
	switch text := string(content); {
	case strings.HasPrefix(text, "broken"):
		return DeclarationExtraction{Supported: true, Partial: true, Err: errors.New("broken"), Settled: true}
	case strings.HasPrefix(text, "retry"):
		return DeclarationExtraction{Supported: true, Partial: true, Err: errors.New("out of time")}
	default:
		return DeclarationExtraction{Supported: true, Declarations: []ExtractedDeclaration{{Name: strings.TrimSpace(text), Kind: "function", Line: 1}}}
	}
}

// Reconciling reads exactly the files whose answer could have changed, and
// the revision advances exactly when an answer did change, whether the
// earlier answer was declarations, a parse error or a size refusal.
func TestReconcileWorkAndRevisionFollowRealChange(t *testing.T) {
	const limit = 64
	big := strings.Repeat("x", limit+1)
	contents := map[string]string{"ok.go": "Alpha", "broken.go": "broken one", "retry.go": "retry", "big.go": big}
	for _, step := range []struct {
		name    string
		write   map[string]string // replaces content
		touched []string          // reported by the watcher without a change
		reads   []string
		changed bool
	}{
		{"nothing", nil, nil, []string{"retry.go"}, false},
		{"reported but unchanged", nil, []string{"ok.go", "broken.go", "big.go"}, []string{"broken.go", "ok.go", "retry.go"}, false},
		{"whole root reported", nil, []string{"."}, []string{"broken.go", "ok.go", "retry.go"}, false},
		{"error rewritten with the same bytes", map[string]string{"broken.go": "broken one"}, nil, []string{"broken.go", "retry.go"}, false},
		{"declarations gain a new file revision", map[string]string{"ok.go": "Alpha"}, nil, []string{"ok.go", "retry.go"}, true},
		{"error fixed", map[string]string{"broken.go": "Beta"}, nil, []string{"broken.go", "retry.go"}, true},
		{"oversized shrinks", map[string]string{"big.go": "Gamma"}, nil, []string{"big.go", "retry.go"}, true},
		{"declarations break", map[string]string{"ok.go": "broken now"}, nil, []string{"ok.go", "retry.go"}, true},
		{"grows too large", map[string]string{"ok.go": big + "y"}, nil, []string{"retry.go"}, true},
	} {
		// A second manager over the same database is a restarted process.
		for _, restart := range []bool{false, true} {
			name := step.name
			if restart {
				name += " after a restart"
			}
			t.Run(name, func(t *testing.T) {
				root, dir := t.TempDir(), t.TempDir()
				write := func(files map[string]string) {
					for rel, text := range files {
						testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(root, rel), []byte(text), 0o600))
					}
				}
				write(contents)
				host := Host{DirPath: func() (string, error) { return dir, nil }}
				mgr, ext := NewManager(host), &recordingExtractor{}
				enumerate := func() DeclarationResult {
					ext.read = nil
					res, err := mgr.Enumerate(t.Context(), "k", Query{ProjectID: "p", RootID: "r", RootPath: root, Extractor: ext, MaxFileBytes: limit})
					testutil.FailErr(t, "enumerate", err)
					slices.Sort(ext.read)
					return res
				}
				invalidate := func(paths ...string) {
					mgr.Invalidate(func(string) ([]string, bool) { return paths, true })
				}
				first := enumerate()
				// Leave sequences behind that are higher than a new store's own.
				for range 3 {
					invalidate(".")
					enumerate()
				}
				if restart {
					mgr.Clear(t.Context())
					mgr = NewManager(host)
					_, err := mgr.StoreFor("k", "p", "r", root)
					testutil.FailErr(t, "reopen store", err)
				}
				write(step.write)
				for rel := range step.write {
					invalidate(rel)
				}
				if step.touched != nil {
					invalidate(step.touched...)
				}
				got := enumerate()
				if !slices.Equal(ext.read, step.reads) {
					t.Errorf("read %v, want %v", ext.read, step.reads)
				}
				if (got.Revision != first.Revision) != step.changed {
					t.Errorf("revision %d after %d, want a change: %v", got.Revision, first.Revision, step.changed)
				}
				fresh := NewManager(Host{DirPath: func() (string, error) { return t.TempDir(), nil }})
				want, err := fresh.Enumerate(t.Context(), "k", Query{ProjectID: "p", RootID: "r", RootPath: root, Extractor: ext, MaxFileBytes: limit})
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
