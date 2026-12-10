package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/credentialname"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The bundled catalog parses, and the generated table holds exactly its entries.
func TestBundledCatalogGeneratesTheTableCredentialnameReads(t *testing.T) {
	raw, err := config.Read(config.CredentialNames)
	testutil.FailErr(t, "config.Read failed", err)
	entries, err := parse(raw)
	testutil.FailErr(t, "parse failed", err)
	got := credentialname.Bundled().Entries()
	if len(got) != len(entries) {
		t.Fatalf("generated table has %d entries, catalog %d", len(got), len(entries))
	}
	for i := range entries {
		if got[i].Name != entries[i].Name || got[i].Match != entries[i].Match || len(got[i].In) != len(entries[i].In) {
			t.Fatalf("entry %d: generated %+v, catalog %+v", i, got[i], entries[i])
		}
	}
}

func TestRunWritesThenChecksTheTable(t *testing.T) {
	out := filepath.Join(t.TempDir(), "names.generated.go")
	if err := run([]string{"--out-go", out, "--check"}); err == nil {
		t.Fatal("check passed with no output file")
	}
	if err := run([]string{"--out-go", out}); err != nil {
		testutil.FailErr(t, "run failed", err)
	}
	if err := run([]string{"--out-go", out, "--check"}); err != nil {
		testutil.FailErr(t, "run failed", err)
	}
	if err := os.WriteFile(out, []byte("package credentialname\n"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := run([]string{"--out-go", out, "--check"}); err == nil {
		t.Fatal("check passed on a stale table")
	}
	if err := run(nil); err == nil {
		t.Fatal("run accepted no output path")
	}
	if err := run([]string{"--unknown"}); err == nil {
		t.Fatal("run accepted an unknown flag")
	}
}

func TestParseRefusesUndeclaredShapes(t *testing.T) {
	for _, doc := range []string{
		"version: 2\nnames: [{name: token, match: contains, in: [url]}]\n",
		"version: 1\nnames: []\n",
		"version: 1\nnames: [{name: Token, match: contains, in: [url]}]\n",
		"version: 1\nnames: [{name: a__b, match: token, in: [url]}]\n",
		"version: 1\nnames: [{name: token, match: prefix, in: [url]}]\n",
		"version: 1\nnames: [{name: token, match: token, in: []}]\n",
		"version: 1\nnames: [{name: token, match: token, in: [header]}]\n",
		"version: 1\nnames: [{name: token, match: token, in: [url, url]}]\n",
		"version: 1\nnames: [{name: token, match: token, in: [url]}, {name: token, match: contains, in: [field]}]\n",
		"version: 1\nnames: [{name: token, match: contains, in: [url], extra: 1}]\n",
		"not: [yaml\n",
	} {
		if _, err := parse([]byte(doc)); err == nil {
			t.Fatalf("parse accepted %q", doc)
		}
	}
}
