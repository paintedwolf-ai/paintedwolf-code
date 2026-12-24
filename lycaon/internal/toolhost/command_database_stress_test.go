//go:build stress

package toolhost

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestStressDatabaseScopedQueries(t *testing.T) {
	f := newComposedProgramFixture(t)
	const files = 1024
	for i := range files {
		name := filepath.Join(f.Dir, fmt.Sprintf("p%04d.go", i))
		data := fmt.Sprintf("package demo\nfunc Item%d() int {return %d}\n", i, i)
		testutil.FailErr(t, "seed source", os.WriteFile(name, []byte(data), 0600))
	}
	reg := &databaseRegistry{workspace.Inventory{Scope: workspace.Scope{Project: "p", Session: f.Session, Actor: "reader"}, Roots: []workspace.Root{{ID: "r1", Label: "root", Variable: "root", Authority: "one", Visible: true, ReadOnly: true}}}}
	path := filepath.Join(t.TempDir(), "private")
	d := workspace.NewDirectory(path, nil)
	defer d.Close()
	frame, err := d.Capture(t.Context(), reg, reg.Scope)
	testutil.FailErr(t, "capture", err)
	f.Configure = func(tc *tools.ToolContext) {
		tc.Host.Databases = frame
		tc.Source.AskMode = true
		tc.Source.ReadOnly = true
	}
	retained, err := databaseCacheBudget()
	testutil.FailErr(t, "retention", err)
	cache, err := frame.SyntaxCache(retained)
	testutil.FailErr(t, "cache", err)
	query := func(source, want string) {
		raw, err := f.Call(t, t.Context(), source)
		testutil.FailErr(t, "query", err)
		var got command.ProgramOutcome
		testutil.FailErr(t, "outcome", json.Unmarshal([]byte(raw), &got))
		if got.Status != 0 || strings.TrimSpace(got.Stdout) != want || got.CompletedEffects != 0 {
			t.Fatalf("%s: %+v", source, got)
		}
	}
	query(`sqlite3 "$db/root.db" 'SELECT path FROM files' | wc -l`, fmt.Sprint(files))
	if cache.Stats().Misses != 0 {
		t.Fatal("file inventory parsed source")
	}
	const scoped = `sqlite3 "$db/root.db" "SELECT name,kind FROM definitions WHERE path='p0017.go' ORDER BY name"`
	query(scoped, "Item17|function\np0017.go|module")
	cold := cache.Stats()
	if cold.Misses != 1 {
		t.Fatalf("path query parsed unrelated files %+v", cold)
	}
	query(scoped, "Item17|function\np0017.go|module")
	warm := cache.Stats()
	if warm.Misses != cold.Misses || warm.Hits+warm.DeclarationHits <= cold.Hits+cold.DeclarationHits {
		t.Fatalf("no syntax reuse: %+v -> %+v", cold, warm)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("read created database area", err)
	}
}
