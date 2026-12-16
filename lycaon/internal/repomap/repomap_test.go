package repomap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWalkSourceFilesExtractsOnlyAdmittedDefinitions(t *testing.T) {
	root := t.TempDir()
	for path, src := range map[string]string{
		"top.go":                                       "package sample\nfunc Exported() {}\ntype Widget struct{}\nfunc (Widget) Method() {}\n",
		".project/generated/schema.go":                 "package generated\nfunc Schema() {}\n",
		"node_modules/pkg/source.go":                   "package pkg\nfunc Dependency() {}\n",
		"lycaon/internal/api.go":                       "package api\nfunc Serve() {}\n",
		settingsoverlay.DirName() + "/rules/config.go": "package rules\nfunc MetaRule() {}\n",
		".git/private.go":                              "package sample\nfunc Internal() {}\n",
		"denied/secret.go":                             "package secret\nfunc Secret() {}\n",
	} {
		abs := filepath.Join(root, path)
		testutil.FailErr(t, "create source directory", os.MkdirAll(filepath.Dir(abs), 0o700))
		testutil.FailErr(t, "write source", os.WriteFile(abs, []byte(src), 0o600))
	}
	var names []string
	opts := SourceWalkOptions{Root: root, Recursive: true, PathIncluded: func(rel string, dir bool) bool { return !(dir && rel == "denied") }}
	stats, err := WalkSourceFiles(t.Context(), opts, func(rel, abs string) error {
		src, err := os.ReadFile(abs)
		if err != nil {
			return err
		}
		out := navigationTags(t.Context(), rel, src)
		if out.Failure != nil || len(out.Tags) == 0 || out.Skip != (SkipStats{}) {
			t.Fatalf("incomplete extraction for %s: %+v", rel, out)
		}
		for _, tag := range out.Tags {
			if tag.File != rel || tag.Language != "go" || tag.Line < 2 {
				t.Fatalf("incorrect source identity: %+v", tag)
			}
			names = append(names, tag.Name)
		}
		return nil
	})
	testutil.FailErr(t, "walk source files", err)
	slices.Sort(names)
	if stats.FilesScanned != 4 || !slices.Equal(names, []string{"Dependency", "Exported", "Method", "Schema", "Serve", "Widget"}) {
		t.Fatalf("walk %+v, definitions %v", stats, names)
	}
}

func TestWalkSourceFilesReportsBoundsAndEarlyStop(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{"one", "two", "three"} {
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, file), []byte(file), 0o600))
	}
	opts := SourceWalkOptions{Root: root, Subpaths: []string{"two", "one", "missing", "three", "one"}, MaxFileBytes: 3}
	var seen []string
	visit := func(rel, _ string) error { seen = append(seen, rel); return nil }
	stats, err := WalkSourceFiles(t.Context(), opts, visit)
	testutil.FailErr(t, "walk bounded selection", err)
	if !slices.Equal(seen, []string{"one", "two"}) || stats != (SourceWalkStats{FilesScanned: 2, UnobservedFiles: 2}) {
		t.Fatalf("selection %v %+v", seen, stats)
	}
	opts.MaxFiles = 1
	seen = nil
	stats, err = WalkSourceFiles(t.Context(), opts, visit)
	testutil.FailErr(t, "walk capped selection", err)
	if !slices.Equal(seen, []string{"one"}) || !stats.FilesCapHit {
		t.Fatalf("cap %v %+v", seen, stats)
	}
	opts.Subpaths = nil
	stats, err = WalkSourceFiles(t.Context(), opts, func(string, string) error { return ErrWalkStop })
	testutil.FailErr(t, "stop after first admitted file", err)
	if stats.FilesScanned != 1 || stats.FilesCapHit {
		t.Fatalf("early stop %+v", stats)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if stats, err = WalkSourceFiles(ctx, opts, visit); !errors.Is(err, context.Canceled) || stats.FilesScanned != 0 {
		t.Fatalf("canceled walk %+v %v", stats, err)
	}
}
