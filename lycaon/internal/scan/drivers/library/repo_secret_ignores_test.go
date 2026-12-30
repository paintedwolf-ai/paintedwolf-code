package library

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/scan"
	scanignore "github.com/lycaon/lycaon/internal/scan/ignores"
)

func TestRepoSecretIgnoresCoverOnlyTestsNotProductionFiles(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	catalog, err := scanignore.LoadIgnoreCatalog([]string{repoRoot})
	if err != nil {
		t.Fatalf("load repo ignore catalog: %v", err)
	}
	if len(catalog.Invalid) != 0 {
		t.Fatalf("repo ignore catalog has invalid entries: %+v", catalog.Invalid)
	}

	scanner, err := NewGitleaksScanner(GitleaksOptions{ID: "gitleaks", Jobs: 2})
	if err != nil {
		t.Fatalf("create gitleaks scanner: %v", err)
	}

	// Synthetic high-entropy token shape built at runtime so the fixture is
	// clearly synthetic while still exercising the real secret scanner rules.
	syntheticToken := "ghp_" + "A9b8C7d6E5f4G3h2J1k9L8m7N6p5Q4r3S2t1"

	tmpRoot := t.TempDir()
	cases := []struct {
		rel         string
		content     string
		wantIgnored bool
	}{
		{
			rel:         "lycaon/internal/sample/prod.go",
			content:     "package sample\nconst token = \"" + syntheticToken + "\"\n",
			wantIgnored: false,
		},
		{
			rel:         "lycaon/internal/sample/prod_test.go",
			content:     "package sample\nconst testToken = \"" + syntheticToken + "\"\n",
			wantIgnored: true,
		},
		{
			rel:         "lycaon-den/src/sample/widget.ts",
			content:     "export const token = \"" + syntheticToken + "\";\n",
			wantIgnored: false,
		},
		{
			rel:         "lycaon-den/src/sample/widget.test.ts",
			content:     "export const testToken = \"" + syntheticToken + "\";\n",
			wantIgnored: true,
		},
		{
			rel:         "lycaon-den/src/sample/widget.test.tsx",
			content:     "export const testToken = \"" + syntheticToken + "\";\n",
			wantIgnored: true,
		},
	}

	for _, tc := range cases {
		full := filepath.Join(tmpRoot, filepath.FromSlash(tc.rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", tc.rel, err)
		}
		if err := os.WriteFile(full, []byte(tc.content), 0o600); err != nil {
			t.Fatalf("write %s: %v", tc.rel, err)
		}
	}

	res, err := scanner.Run(context.Background(), scan.ScanRequest{ProjectDir: tmpRoot})
	if err != nil {
		t.Fatalf("run gitleaks scanner on synthetic tree: %v", err)
	}

	now := time.Now().UTC()
	foundByPath := map[string]bool{}
	ignoredByPath := map[string]bool{}
	for _, f := range res.Findings {
		if len(f.Locations) == 0 {
			continue
		}
		rawURI := f.Locations[0].URI
		var rel string
		if filepath.IsAbs(rawURI) {
			r, relErr := filepath.Rel(tmpRoot, rawURI)
			if relErr != nil {
				t.Fatalf("rel path for %s: %v", rawURI, relErr)
			}
			rel = filepath.ToSlash(r)
		} else {
			rel = filepath.ToSlash(rawURI)
		}
		foundByPath[rel] = true
		subj := scanignore.IgnoreSubjectFor(f)
		subj.Path = rel
		if _, ignored := catalog.Match(subj, now); ignored {
			ignoredByPath[rel] = true
		}
	}

	for _, tc := range cases {
		if !foundByPath[tc.rel] {
			t.Errorf("%s: synthetic secret was not detected by gitleaks scanner", tc.rel)
			continue
		}
		if got := ignoredByPath[tc.rel]; got != tc.wantIgnored {
			t.Errorf("%s: ignored=%v, want %v", tc.rel, got, tc.wantIgnored)
		}
	}
}
