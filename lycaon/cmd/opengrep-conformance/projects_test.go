package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProjectCorpusRejectsUnreviewedAndEscapingCases(t *testing.T) {
	valid := "projects:\n- name: example\n  language: python\n  adjudication: Constant code is safe\n  files:\n    app.py: pass\n  findings: []\n"
	for name, body := range map[string]string{
		"escape":          strings.Replace(valid, "app.py:", "../app.py:", 1),
		"no-adjudication": strings.Replace(valid, "  adjudication: Constant code is safe\n", "", 1),
		"unknown-field":   valid + "  unexpected: true\n",
		"empty":           "projects: []\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cases.yaml")
			testutil.FailErr(t, "write corpus", os.WriteFile(path, []byte(body), 0o600))
			if _, err := loadProjects(path); err == nil {
				t.Fatal("invalid corpus accepted")
			}
		})
	}
}

func TestEvaluateProjectsHashesLoadedCorpusBytesWithoutRereading(t *testing.T) {
	t.Chdir(configlayout.FindModuleRoot())
	tmp := t.TempDir()
	corpusPath := filepath.Join(tmp, "corpus.yaml")
	original := []byte("projects:\n- name: example\n  language: python\n  adjudication: Constant code is safe\n  files:\n    app.py: \"pass\\n\"\n  findings: []\n")
	testutil.FailErr(t, "write corpus", os.WriteFile(corpusPath, original, 0o600))
	wantDigest := fmt.Sprintf("%x", sha256.Sum256(original))

	rulesPath := filepath.Join(tmp, "candidate-rules.yaml")
	testutil.FailErr(t, "create rules fifo", syscall.Mkfifo(rulesPath, 0o600))
	minimalRules := []byte("rules:\n- id: test-rule\n  languages: [python]\n  severity: WARNING\n  message: test\n  pattern: eval(...)\n  metadata:\n    cwe: [CWE-95]\n")

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		// Blocks until loadProjectRules opens rulesPath, which happens after loadProjects(corpusPath) completes.
		f, err := os.OpenFile(rulesPath, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		_ = os.WriteFile(corpusPath, []byte("mutated-after-load\n"), 0o600)
		_, _ = f.Write(minimalRules)
		_ = f.Close()
	}()
	t.Cleanup(func() {
		select {
		case <-writerDone:
			return
		default:
		}
		if f, err := os.Open(rulesPath); err == nil {
			_, _ = io.ReadAll(f)
			_ = f.Close()
		}
		<-writerDone
	})

	scanner := filepath.Join(tmp, "fake-opengrep")
	scannerScript := "#!/bin/sh\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = --output ]; then shift; destination=$1; fi\n  shift\ndone\nprintf '{\"results\":[]}\\n' > \"$destination\"\n"
	testutil.FailErr(t, "write fake scanner", os.WriteFile(scanner, []byte(scannerScript), 0o700))

	origStdout := os.Stdout
	r, w, err := os.Pipe()
	testutil.FailErr(t, "create stdout pipe", err)
	os.Stdout = w
	var outBuf bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(&outBuf, r)
	}()

	evalErr := evaluateProjects(scanner, corpusPath, rulesPath, projectEvaluationOptions{
		Repeats: 1,
		Mode:    "intraprocedural",
		Timeout: defaultProjectTimeout,
	})
	_ = w.Close()
	os.Stdout = origStdout
	<-readDone
	_ = r.Close()
	testutil.FailErr(t, "evaluateProjects", evalErr)

	firstLine, _, _ := strings.Cut(outBuf.String(), "\n")
	var identity map[string]string
	testutil.FailErr(t, "decode evaluation identity", json.Unmarshal([]byte(firstLine), &identity))
	if identity["corpus_sha256"] != wantDigest {
		t.Fatalf("corpus_sha256 = %q, want %q (corpus file was re-read instead of hashing loaded bytes)", identity["corpus_sha256"], wantDigest)
	}
}

func TestAllOpengrepProjectCorporaLoadWithoutScanner(t *testing.T) {
	dir := filepath.Join("..", "..", "test", "testdata", "opengrep-projects")
	matches, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	testutil.FailErr(t, "glob opengrep project corpora", err)
	if len(matches) == 0 {
		t.Fatalf("no opengrep project corpora found in %s", dir)
	}
	for _, path := range matches {
		t.Run(filepath.Base(path), func(t *testing.T) {
			projects, err := loadProjects(path)
			testutil.FailErr(t, "load opengrep project corpus", err)
			if len(projects.Projects) == 0 {
				t.Fatalf("corpus %s loaded zero projects", path)
			}
		})
	}
}
