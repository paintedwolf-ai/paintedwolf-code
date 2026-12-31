package survey

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

type surveyLeftOutStub struct {
	held map[string]bool
	left []string
}

func (s *surveyLeftOutStub) NamesOnly() bool     { return false }
func (s *surveyLeftOutStub) Holds(p string) bool { return s.held[filepath.Clean(p)] }
func (s *surveyLeftOutStub) Leave(p string) bool {
	if s.held[filepath.Clean(p)] {
		s.left = append(s.left, filepath.Clean(p))
		return true
	}
	return false
}
func (s *surveyLeftOutStub) CopyLacks() bool                { return len(s.left) > 0 }
func (s *surveyLeftOutStub) Closes(string) bool             { return false }
func (s *surveyLeftOutStub) ForNames() sandbox.LeftOutFiles { return s }
func (s *surveyLeftOutStub) LeaveCommits(int)               {}
func (s *surveyLeftOutStub) Key() string                    { return "survey-held" }

func TestNoteLeftOutRecordsHeldSummaryEntries(t *testing.T) {
	dir := t.TempDir()
	secretDir := filepath.Join(dir, "sub", "secret")
	testutil.FailErr(t, "mkdir secret", os.MkdirAll(secretDir, 0o755))
	testutil.FailErr(t, "write secret", os.WriteFile(filepath.Join(secretDir, "k.txt"), []byte("x\n"), 0o600))
	testutil.FailErr(t, "write plain", os.WriteFile(filepath.Join(dir, "plain.txt"), []byte("ok\n"), 0o644))

	cat := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", cat.Drain(t.Context())) })

	lo := &surveyLeftOutStub{
		held: map[string]bool{filepath.Clean(secretDir): true},
	}
	scope := sandbox.CompiledReadScope{
		Key:  "base:survey-held",
		Held: func(rel string) bool { return rel == "sub/secret" },
	}
	treeScope := storedScope(scope, ".", false)
	if treeScope.Held == nil || !treeScope.Held("sub/secret") {
		t.Fatal("storedScope did not propagate Held predicate")
	}

	r, status, err := cat.Trees.OpenSummary(t.Context(), "p1", sourcecatalog.Root{ID: "r1", Path: dir}, treeScope, 30*time.Second)
	testutil.FailErr(t, "OpenSummary", err)
	if r == nil || status.State != sourcecatalog.StateReady {
		t.Fatalf("OpenSummary status = %+v", status)
	}
	t.Cleanup(func() { _ = r.Close() })

	// Without LeftOutFiles in ctx, noteLeftOut is a no-op.
	testutil.FailErr(t, "noteLeftOut without ctx files", noteLeftOut(t.Context(), r, dir, "."))

	ctx := sandbox.WithLeftOutFiles(t.Context(), lo)
	testutil.FailErr(t, "noteLeftOut with ctx files", noteLeftOut(ctx, r, dir, "sub"))
	if len(lo.left) != 1 || lo.left[0] != filepath.Clean(secretDir) {
		t.Fatalf("noteLeftOut recorded %v, want [%s]", lo.left, filepath.Clean(secretDir))
	}
}
