package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCLIRejectsZeroProjectTimeoutAndMissingScanner(t *testing.T) {
	var stderr bytes.Buffer
	if code := cli([]string{"-projects", "cases.yaml", "-project-timeout", "0s"}, &stderr); code != 1 || !strings.Contains(stderr.String(), "timeout") {
		t.Fatalf("zero project timeout exit=%d stderr=%q, want exit 1 with timeout error", code, stderr.String())
	}

	stderr.Reset()
	if code := cli([]string{"-admit", "intraprocedural"}, &stderr); code != 1 {
		t.Fatalf("-admit without -projects exit=%d, want 1", code)
	}

	t.Chdir(configlayout.FindModuleRoot())
	stderr.Reset()
	missingScanner := filepath.Join(t.TempDir(), "missing-opengrep")
	if code := cli([]string{"-opengrep", missingScanner, "-language", "python"}, &stderr); code != 1 {
		t.Fatalf("missing scanner exit=%d stderr=%q, want 1", code, stderr.String())
	}
}

func TestCLIRejectsPositionalArgsAndLanguageWithProjects(t *testing.T) {
	var stderr bytes.Buffer
	if code := cli([]string{"-projects", "missing.yaml", "extra-arg"}, &stderr); code != 2 || !strings.Contains(stderr.String(), "positional") {
		t.Fatalf("unexpected positional arg exit=%d stderr=%q, want exit 2 with positional argument error", code, stderr.String())
	}

	stderr.Reset()
	if code := cli([]string{"-projects", "missing.yaml", "-language", "python"}, &stderr); code != 1 || !strings.Contains(stderr.String(), "-language") || !strings.Contains(stderr.String(), "-projects") {
		t.Fatalf("-language with -projects exit=%d stderr=%q, want exit 1 rejecting -language with -projects", code, stderr.String())
	}
}

func TestRunAppliesCompleteCoverageCheckToShippingCorpusWithTrailingSlash(t *testing.T) {
	moduleRoot := configlayout.FindModuleRoot()
	tmp := t.TempDir()
	entries, err := os.ReadDir(moduleRoot)
	testutil.FailErr(t, "read module root", err)
	for _, entry := range entries {
		if entry.Name() == "test" {
			continue
		}
		testutil.FailErr(t, "symlink module entry", os.Symlink(filepath.Join(moduleRoot, entry.Name()), filepath.Join(tmp, entry.Name())))
	}
	testutil.FailErr(t, "create empty shipping corpus dir", os.MkdirAll(filepath.Join(tmp, "test", "testdata", "opengrep"), 0o750))
	t.Chdir(tmp)

	missingScanner := filepath.Join(tmp, "missing-opengrep")
	err = run(missingScanner, "", "test/testdata/opengrep/", "")
	if err == nil || !strings.Contains(err.Error(), "missing security corpus") {
		t.Fatalf("trailing slash skipped complete shipping coverage check: got err=%v, want missing security corpus error", err)
	}
}
