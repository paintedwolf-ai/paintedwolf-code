package main

import (
	"os"
	"path/filepath"
	"slices"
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
	bundled := credentialname.Bundled()
	for _, ctx := range credentialname.Contexts() {
		var want []string
		for _, e := range entries {
			if slices.Contains(e.In, ctx) {
				want = append(want, e.Name)
			}
		}
		if got := bundled.Names(ctx); !slices.Equal(got, want) {
			t.Fatalf("%s names: generated %v, catalog %v", ctx, got, want)
		}
	}
	for _, e := range entries {
		for _, ctx := range e.In {
			if !bundled.Matches(ctx, e.Name) {
				t.Fatalf("bundled catalog did not match %q in %s", e.Name, ctx)
			}
		}
	}
}

func TestGeneratedHostAndPreviewNamesStayCurrentTogether(t *testing.T) {
	root := t.TempDir()
	host, den := filepath.Join(root, "names.generated.go"), filepath.Join(root, "names.generated.ts")
	args := []string{"--out-go", host, "--out-ts", den}
	check := append([]string{"--check"}, args...)
	if err := run(check); err == nil {
		t.Fatal("check passed with absent outputs")
	}
	for _, file := range []string{host, den} {
		testutil.FailErr(t, "generate", run(args))
		testutil.FailErr(t, "verify", run(check))
		testutil.FailErr(t, "truncate", os.Truncate(file, 0))
		if err := run(check); err == nil {
			t.Fatalf("accepted stale %s", file)
		}
	}
	for _, invalid := range [][]string{nil, args[:2], args[2:], {"--unknown"}} {
		if err := run(invalid); err == nil {
			t.Fatalf("accepted incomplete outputs %v", invalid)
		}
	}
}

func TestContextSelection(t *testing.T) {
	entries, err := parse([]byte(`version: 1
names:
  - {name: token, match: token, in: [all]}
  - {name: key, match: token, in: [url]}
`))
	testutil.FailErr(t, "parse", err)
	if len(entries) != 2 || !slices.Equal(entries[0].In, credentialname.Contexts()) ||
		!slices.Equal(entries[1].In, []credentialname.Context{credentialname.URL}) {
		t.Fatalf("unexpected credential scopes: %v", entries)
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
		"version: 1\nnames: [{name: token, match: token, in: [all, url]}]\n",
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
