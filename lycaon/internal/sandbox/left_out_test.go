package sandbox

import (
	"path/filepath"
	"strings"
	"testing"
)

type stubLeftOut struct {
	namesOnly bool
	held      map[string]bool
	left      []string
	key       string
}

func (s *stubLeftOut) NamesOnly() bool            { return s.namesOnly }
func (s *stubLeftOut) Holds(p string) bool        { return s.held[filepath.Clean(p)] }
func (s *stubLeftOut) LeaveUnruled(p string) bool { return s.Leave(p) }

func (s *stubLeftOut) Leave(p string) bool {
	if s.held[filepath.Clean(p)] {
		s.left = append(s.left, filepath.Clean(p))
		return true
	}
	return false
}
func (s *stubLeftOut) CopyLacks() bool        { return len(s.left) > 0 }
func (s *stubLeftOut) Closes(string) bool     { return false }
func (s *stubLeftOut) ForNames() LeftOutFiles { return s }
func (s *stubLeftOut) LeaveCommits(int)       {}
func (s *stubLeftOut) Key() string            { return s.key }

func TestCompiledReadScopeAppliesLeftOutFiles(t *testing.T) {
	dir := t.TempDir()
	secretAbs := filepath.Clean(filepath.Join(dir, ".env"))
	lo := &stubLeftOut{
		held: map[string]bool{secretAbs: true},
		key:  "k1",
	}

	ctx := WithLeftOutFiles(t.Context(), lo)
	if got := LeftOutFilesFrom(ctx); got != lo {
		t.Fatalf("LeftOutFilesFrom = %v, want %v", got, lo)
	}

	base := CompiledReadScope{Key: "base"}
	scoped := base.leaveOut(ctx, dir)
	if !strings.HasSuffix(scoped.Key, ":k1") {
		t.Fatalf("scoped.Key = %q, want suffix :k1", scoped.Key)
	}
	if !scoped.Held(".env") || scoped.Held("plain.txt") || scoped.Held(".") {
		t.Fatalf("Held(.env)=%v Held(plain.txt)=%v Held(.)=%v", scoped.Held(".env"), scoped.Held("plain.txt"), scoped.Held("."))
	}
	if scoped.Filter(".env", false) || !scoped.Filter("plain.txt", false) || !scoped.Filter(".", true) {
		t.Fatalf("Filter did not exclude held .env while keeping plain.txt and root")
	}
	if len(lo.left) != 1 || lo.left[0] != secretAbs {
		t.Fatalf("left = %v, want [%s]", lo.left, secretAbs)
	}

	// NamesOnly still filters held files when Key is non-empty.
	lo.namesOnly = true
	namesScoped := base.leaveOut(ctx, dir)
	if !strings.HasSuffix(namesScoped.Key, ":k1") || !namesScoped.Held(".env") {
		t.Fatalf("NamesOnly scope did not apply held files: %+v", namesScoped)
	}

	// Empty key leaves the scope untouched.
	lo.key = ""
	unchanged := base.leaveOut(ctx, dir)
	if unchanged.Key != "base" || unchanged.Held != nil {
		t.Fatalf("empty-key scope changed: %+v", unchanged)
	}
}
