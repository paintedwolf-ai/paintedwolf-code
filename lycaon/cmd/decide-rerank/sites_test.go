package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHarvestAndEvaluateIndexedProjectSearch(t *testing.T) {
	root, out := t.TempDir(), t.TempDir()
	for name, src := range map[string]string{"main.go": "package main\nfunc rerankTarget() {}\n", "other.go": "package main\nfunc other() { rerankTarget() }\n"} {
		testutil.FailErr(t, "write corpus file", os.WriteFile(filepath.Join(root, name), []byte(src), 0o600))
	}
	units, pairs := filepath.Join(out, "units.jsonl"), filepath.Join(out, "pairs.jsonl")
	results, dump := filepath.Join(out, "report.json"), filepath.Join(out, "rows.jsonl")
	testutil.FailErr(t, "harvest definitions", runHarvest(t.Context(), []string{"--repo", root, "--name", "corpus", "--out", units}))
	var defs []unit
	testutil.FailErr(t, "read units", readJSONL(units, &defs))
	if len(defs) != 2 || defs[0].Symbol != "rerankTarget" || defs[0].File != "main.go" || defs[0].Line != 2 {
		t.Fatalf("harvested %+v", defs)
	}
	testutil.FailErr(t, "write pairs", writeJSONL(pairs, []pair{
		{Repo: "corpus", File: "main.go", Symbol: "rerankTarget", Task: "find declaration", Query: "rerankTarget"},
		{Repo: "corpus", File: "main.go", Task: "no query", Query: " "},
	}))
	args := []string{"--repo", root, "--name", "corpus", "--units", units, "--pairs", pairs, "--no-engine", "--json", results, "--dump", dump, "--site"}
	if err := runEval(t.Context(), append(args, string(decide.SiteWebPages))); err == nil {
		t.Fatal("live site accepted offline")
	}
	testutil.FailErr(t, "evaluate project search", runEval(t.Context(), append(args, string(decide.SiteProjectSearch))))
	raw, err := os.ReadFile(results)
	testutil.FailErr(t, "read report", err)
	var rep report
	testutil.FailErr(t, "decode report", json.Unmarshal(raw, &rep))
	if rep.Site != decide.SiteProjectSearch || rep.Missing != 0 || len(rep.Outcomes) != 1 || rep.Skipped["pair carries no search query"] != 1 {
		t.Fatalf("report %+v", rep)
	}
	var rows []dumpRow
	testutil.FailErr(t, "read observations", readJSONL(dump, &rows))
	if len(rows) != 1 || len(rows[0].Candidates) != 2 {
		t.Fatalf("observations %+v", rows)
	}
	for _, c := range rows[0].Candidates {
		if c.Target != (c.File == "main.go") || c.Line != 2 {
			t.Fatalf("wrong search target: %+v", c)
		}
	}
}

func TestHarvestKeepsToTheIncludedFolders(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"api/v1/a.go", "api/b.go", "apis/c.go", "d.go"} {
		file := filepath.Join(root, filepath.FromSlash(name))
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(file), 0o700))
		testutil.FailErr(t, "write source", os.WriteFile(file, []byte("package p\nfunc f() {}\n"), 0o600))
	}
	units := filepath.Join(t.TempDir(), "units.jsonl")
	testutil.FailErr(t, "harvest definitions", runHarvest(t.Context(), []string{
		"--repo", root, "--name", "corpus", "--out", units, "--include", "api/v1/, d.go",
	}))
	var defs []unit
	testutil.FailErr(t, "read units", readJSONL(units, &defs))
	var files []string
	for _, def := range defs {
		files = append(files, def.File)
	}
	if !slices.Equal(files, []string{"api/v1/a.go", "d.go"}) {
		t.Fatalf("harvested %v", files)
	}
}
