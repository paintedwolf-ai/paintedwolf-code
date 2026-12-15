package toolhost

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// A single query visits every grammar through both installed routes. The
// independent marker set specifies exact byte offsets, not parser ordinals.
func verifyPythonGrammarMatrix(t *testing.T, ctx context.Context, f *programtest.Fixture, run func(map[string]any) portablepython.ToolResponse) {
	t.Helper()
	for pass := range 2 {
		files := map[string]string{}
		for _, s := range grammar.Samples {
			path := s.Lang + "/" + s.Path
			src := s.Text
			if pass != 0 && s.Lang == "python" {
				src = "# π\n" + src
			}
			if pass == 0 || s.Lang == "python" {
				file := filepath.Join(f.Dir, filepath.FromSlash(path))
				testutil.FailErr(t, "create language directory", os.MkdirAll(filepath.Dir(file), 0700))
				testutil.FailErr(t, "seed grammar", os.WriteFile(file, []byte(src), 0600))
			}
			files[path] = src
		}
		sql, want := grammar.Containment(t, files, false)
		raw, err := f.Call(t, ctx, "sqlite3 \"$db/root.db\" \""+sql+"\"")
		testutil.FailErr(t, "native grammar query", err)
		var cli command.ProgramOutcome
		testutil.FailErr(t, "native grammar result", json.Unmarshal([]byte(raw), &cli))
		if cli.Status != 0 || cli.Stdout != want || cli.CompletedEffects != 0 {
			t.Fatalf("native grammar pass %d: %+v want %q", pass, cli, want)
		}
		code := fmt.Sprintf("import os, sqlite3\nfrom pathlib import Path\nwith sqlite3.connect(Path(os.environ[\"db\"]) / \"root.db\") as db:\n    for row in db.execute(%q):\n        print(*row,sep='|')\n", sql)
		guest := run(map[string]any{"code": code})
		if guest.Stdout != want || guest.Workspace.Rows != len(files) || guest.Workspace.Refused != 0 {
			t.Fatalf("direct Python grammar pass %d: %+v want %q", pass, guest, want)
		}
	}
}
