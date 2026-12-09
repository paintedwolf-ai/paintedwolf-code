package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
)

func TestRenderMatchesTheCommittedSnapshot(t *testing.T) {
	root := configlayout.FindModuleRoot()
	path := filepath.Join(root, "..", "schemas", "workflow_vocabulary.json")
	committed, err := os.ReadFile(path)
	testutil.FailErr(t, "read file", err)
	if got := render(); string(committed) != got {
		t.Fatalf("render drift: committed %d bytes, rendered %d — run ./task codegen:vocabulary-catalog", len(committed), len(got))
	}
}

func TestRenderShapesTheVocabularyDocument(t *testing.T) {
	var doc struct {
		Schema  string                    `json:"$schema"`
		Entries []vocabulary.CatalogEntry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(render()), &doc); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	if doc.Schema != "./workflow_vocabulary.schema.json" {
		t.Errorf("$schema %q", doc.Schema)
	}
	if len(doc.Entries) == 0 {
		t.Fatal("no catalog entries")
	}
	if !reflect.DeepEqual(doc.Entries, vocabulary.ExportCatalog()) {
		t.Fatalf("rendered entries diverge from the catalog: %d vs %d", len(doc.Entries), len(vocabulary.ExportCatalog()))
	}
}

func sourceArgs(root string) []string {
	return []string{
		"--denials", filepath.Join(root, "internal", "vocabulary", "denied_terms.yaml"),
		"--retirements", filepath.Join(root, "..", "schemas", "agent-public-retirements.json"),
	}
}

func TestRunGeneratesAndChecksEveryOutput(t *testing.T) {
	root := configlayout.FindModuleRoot()
	dir := t.TempDir()
	out := filepath.Join(dir, "workflow_vocabulary.json")
	outDenials := filepath.Join(dir, "denied_terms.generated.go")
	args := append([]string{"--out", out, "--out-denials-go", outDenials}, sourceArgs(root)...)
	if err := run(args); err != nil {
		t.Fatalf("generate: %v", err)
	}
	generated, err := os.ReadFile(out)
	testutil.FailErr(t, "read generated snapshot", err)
	if string(generated) != render() {
		t.Fatalf("generated snapshot diverges from render(): %d vs %d bytes", len(generated), len(render()))
	}
	denials, err := os.ReadFile(outDenials)
	testutil.FailErr(t, "read generated denials", err)
	committed, err := os.ReadFile(filepath.Join(root, "internal", "vocabulary", "denied_terms.generated.go"))
	testutil.FailErr(t, "read committed denials", err)
	if string(denials) != string(committed) {
		t.Fatal("committed denied term table is stale — run ./task codegen:vocabulary-catalog")
	}
	if err := run(append(args, "--check")); err != nil {
		t.Fatalf("check fresh outputs: %v", err)
	}
	for _, path := range []string{out, outDenials} {
		fresh, err := os.ReadFile(path)
		testutil.FailErr(t, "read output", err)
		testutil.FailErr(t, "make output stale", os.WriteFile(path, []byte("stale"), 0o600))
		if err := run(append(args, "--check")); err == nil {
			t.Fatalf("stale %s passed the check", filepath.Base(path))
		}
		testutil.FailErr(t, "restore output", os.WriteFile(path, fresh, 0o600))
	}
}

func TestRunRefusesMissingOrBadInputs(t *testing.T) {
	root := configlayout.FindModuleRoot()
	dir := t.TempDir()
	outputs := []string{"--out", filepath.Join(dir, "a.json"), "--out-denials-go", filepath.Join(dir, "b.go")}
	bad := filepath.Join(dir, "bad")
	testutil.FailErr(t, "write bad input", os.WriteFile(bad, []byte("{"), 0o600))
	noSuccessor := filepath.Join(dir, "no-successor.json")
	testutil.FailErr(t, "write retirements", os.WriteFile(noSuccessor, []byte(`{"vocabularies":{"workflow_terms":{"retired":[]}}}`), 0o600))
	cases := [][]string{
		nil,
		{"--unknown"},
		append(append([]string{}, outputs...), "--denials", bad, "--retirements", sourceArgs(root)[3]),
		append(append([]string{}, outputs...), "--denials", sourceArgs(root)[1], "--retirements", bad),
		append(append([]string{}, outputs...), "--denials", filepath.Join(dir, "missing"), "--retirements", sourceArgs(root)[3]),
		append(append([]string{}, outputs...), "--denials", sourceArgs(root)[1], "--retirements", filepath.Join(dir, "missing")),
		append(append([]string{}, outputs...), "--denials", sourceArgs(root)[1], "--retirements", noSuccessor),
	}
	for i, args := range cases {
		if err := run(args); err == nil {
			t.Errorf("case %d succeeded", i)
		}
	}
}
