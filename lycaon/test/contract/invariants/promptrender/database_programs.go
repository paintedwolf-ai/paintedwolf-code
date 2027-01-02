package promptrender

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing/fstest"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

	"github.com/lycaon/lycaon/internal/toolreach"
)

// Resolve the rendered Bash examples against a virtual inventory. A space
// forces the shell to distinguish a quoted directory from field splitting.
// Only the query on the first visible database is advertised, and the reader
// must be able to run it.
func checkDatabasePrograms(ctx context.Context, reach toolreach.Request, rendered string, roots []databaseAxis, visible, index bool) error {
	const dir = "managed files"
	entries := fstest.MapFS{dir + "/sidecar.db-wal": {}}
	var first, namespace, address string
	for _, r := range roots {
		if !visible || r.hidden {
			continue
		}
		p := dir + "/" + r.basename
		if first == "" {
			first, namespace, address = p, r.namespace, "@"+r.namespace+"/"+r.basename
		}
		entries[p] = &fstest.MapFile{}
	}
	env := expand.ListEnviron(namespace + "=" + dir)
	cfg := &expand.Config{Env: env, ReadDir2: func(path string) ([]fs.DirEntry, error) { return entries.ReadDir(filepath.ToSlash(path)) }}
	queried := false
	for i, segment := range strings.Split(rendered, "`") {
		fields := strings.Fields(segment)
		if i%2 == 0 || len(fields) < 2 || (fields[0] != "ls" && fields[0] != "sqlite3") {
			continue
		}
		script, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(segment), "")
		if err != nil || len(script.Stmts) != 1 {
			return fmt.Errorf("invalid program %q", segment)
		}
		stmt := script.Stmts[0]
		call, ok := stmt.Cmd.(*syntax.CallExpr)
		if !ok || len(call.Assigns) != 0 || len(stmt.Redirs) != 0 || stmt.Background || stmt.Negated {
			return fmt.Errorf("expected a simple read %q", segment)
		}
		args, err := expand.Fields(cfg, call.Args[1:]...)
		if err != nil {
			return err
		}
		for i := range args {
			args[i] = filepath.ToSlash(args[i])
		}
		if fields[0] == "ls" || queried || !index || first == "" || len(args) != 2 || args[0] != first {
			return fmt.Errorf("%s reached %q, authorized discovery on %q", fields[0], args, first)
		}
		if !reach.ProgramInvocation(ctx, "sqlite3", address, args[1]) {
			return fmt.Errorf("the reader cannot run %q", segment)
		}
		queried = true
	}
	if queried != index {
		return fmt.Errorf("discovery advertised=%t, want %t", queried, index)
	}
	return nil
}

func checkPythonFolder(rendered, key string, scratch bool) error {
	const scratchForm = "`os.environ[\"scratch\"]`"
	if got, want := strings.Count(rendered, scratchForm), scratch && key != ""; got > 1 || (got == 1) != want {
		return fmt.Errorf("scratch lookup shown %d times, want shown %t", got, want)
	}
	rendered = strings.Replace(rendered, scratchForm, "", 1)
	n := 0
	for i, segment := range strings.Split(rendered, "`") {
		if i%2 == 0 || !strings.HasPrefix(segment, "os.environ[") {
			continue
		}
		if key == "" || segment != fmt.Sprintf("os.environ[%q]", key) || n != 0 {
			return fmt.Errorf("folder lookup %q did not uniquely address %q", segment, key)
		}
		n++
	}
	if key != "" && n == 0 {
		return fmt.Errorf("missing guest folder lookup for %q", key)
	}
	return nil
}
