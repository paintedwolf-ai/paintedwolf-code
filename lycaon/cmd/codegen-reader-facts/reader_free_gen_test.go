package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReaderFreeClassificationTracksCatalogChanges(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	input := filepath.Join(root, "config", filepath.FromSlash(config.ReaderFreeTemplates.String()))
	output := filepath.Join(root, "reader_free_templates.generated.go")
	testutil.FailErr(t, "create catalog directory", os.MkdirAll(filepath.Dir(input), 0o750))
	write := func(data string) {
		t.Helper()
		testutil.FailErr(t, "write catalog", os.WriteFile(input, []byte("templates:\n"+data), 0o600))
	}
	write("  fixture/a: utility\n  fixture/b: structural_inject\n")
	testutil.FailErr(t, "generate", syncReaderFreeTemplates(root, output, false))
	write("  fixture/b: structural_inject\n  fixture/a: utility\n")
	testutil.FailErr(t, "reordered entries are equivalent", syncReaderFreeTemplates(root, output, true))
	first, err := os.ReadFile(output)
	testutil.FailErr(t, "read generated table", err)
	write("  fixture/a: structural_guidance\n  fixture/b: structural_inject\n")
	if err := syncReaderFreeTemplates(root, output, true); err == nil {
		t.Fatal("accepted a stale reader-free classification")
	}
	testutil.FailErr(t, "regenerate", syncReaderFreeTemplates(root, output, false))
	second, err := os.ReadFile(output)
	testutil.FailErr(t, "read updated table", err)
	if bytes.Equal(first, second) {
		t.Fatal("classification change did not reach generated table")
	}
	write("  fixture/a: unknown_kind\n")
	if err := syncReaderFreeTemplates(root, output, false); err == nil {
		t.Fatal("accepted an undeclared reader-free kind")
	}
	current, err := os.ReadFile(output)
	testutil.FailErr(t, "read last good table", err)
	if !bytes.Equal(current, second) {
		t.Fatal("invalid classification replaced last valid table")
	}
}
