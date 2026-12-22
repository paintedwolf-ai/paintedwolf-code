package promptrender

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing/fstest"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Resolve the rendered Bash examples against a virtual inventory. A space
// forces the shell to distinguish a quoted directory from field splitting.
// An extra non-database entry distinguishes the db glob from a broad listing.
func checkDatabasePrograms(rendered string, roots []databaseAxis, visible, list, query, index, writeExample bool) (string, error) {
	const dir = "managed files"
	entries := fstest.MapFS{dir + "/sidecar.db-wal": {}}
	var wantPaths []string
	var first, namespace string
	for _, r := range roots {
		if !visible || r.hidden {
			continue
		}
		p := dir + "/" + r.basename
		if first == "" {
			first, namespace = p, r.namespace
		}
		entries[p] = &fstest.MapFile{}
		wantPaths = append(wantPaths, p)
	}
	slices.Sort(wantPaths)
	env := expand.ListEnviron(namespace + "=" + dir)
	cfg := &expand.Config{Env: env, ReadDir2: func(path string) ([]fs.DirEntry, error) { return entries.ReadDir(filepath.ToSlash(path)) }}
	listed, queried := false, false
	var writtenSQL string
	for i, segment := range strings.Split(rendered, "`") {
		fields := strings.Fields(segment)
		if i%2 == 0 || len(fields) < 2 || (fields[0] != "ls" && fields[0] != "sqlite3") {
			continue
		}
		script, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(segment), "")
		if err != nil || len(script.Stmts) != 1 {
			return "", fmt.Errorf("invalid program %q", segment)
		}
		stmt := script.Stmts[0]
		call, ok := stmt.Cmd.(*syntax.CallExpr)
		if !ok || len(call.Assigns) != 0 || len(stmt.Redirs) != 0 || stmt.Background || stmt.Negated {
			return "", fmt.Errorf("expected a simple command %q", segment)
		}
		args, err := expand.Fields(cfg, call.Args[1:]...)
		if err != nil {
			return "", err
		}
		for i := range args {
			args[i] = filepath.ToSlash(args[i])
		}
		switch fields[0] {
		case "ls":
			if listed || !list || len(args) == 0 || !slices.Equal(args, wantPaths) {
				return "", fmt.Errorf("listing reached %q, authorized %q", args, wantPaths)
			}
			listed = true
		case "sqlite3":
			if first == "" || len(args) != 2 || args[0] != first || strings.TrimSpace(args[1]) == "" {
				return "", fmt.Errorf("query reached %q, authorized %q", args, first)
			}
			if isSQLWriteForm(args[1]) {
				if !writeExample || writtenSQL != "" {
					return "", fmt.Errorf("unexpected SQL write form %q (writeExample=%t)", args[1], writeExample)
				}
				writtenSQL = args[1]
				continue
			}
			if queried || !(query || index) {
				return "", fmt.Errorf("query reached %q, authorized %q", args, first)
			}
			if index != (args[1] == ".tables") {
				return "", fmt.Errorf("unexpected discovery operation %q", args[1])
			}
			queried = true
		}
	}
	if listed != list || queried != (query || index) || (writtenSQL != "") != writeExample {
		return "", fmt.Errorf("programs list=%t query=%t write=%t, want %t %t %t", listed, queried, writtenSQL != "", list, query || index, writeExample)
	}
	return writtenSQL, nil
}

func isSQLWriteForm(sql string) bool {
	upper := strings.ToUpper(strings.TrimSpace(sql))
	for _, prefix := range []string{"CREATE ", "INSERT ", "UPDATE ", "DELETE ", "DROP ", "ALTER ", "REPLACE "} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// checkNoWriteFormsInReadOnlyCell enforces that a read-only database cell never
// renders a SQL or Python write form (including plan writes).
func checkNoWriteFormsInReadOnlyCell(rendered string) error {
	upper := strings.ToUpper(rendered)
	for _, form := range []string{"CREATE TABLE", "INSERT INTO", "UPDATE ", "DELETE FROM", "DB.COMMIT("} {
		if strings.Contains(upper, form) {
			return fmt.Errorf("read-only cell rendered write form %q", form)
		}
	}
	return nil
}

func checkPythonFolder(rendered, key string) error {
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
