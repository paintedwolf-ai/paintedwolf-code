package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLoadToolRetirementsRejectsDuplicateToolNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "retirements.json")
	body := `{"vocabularies": {"tools": {"old_tool": ["first"], "old_tool": ["second"]}}}`
	testutil.FailErr(t, "write duplicate retirements fixture", os.WriteFile(path, []byte(body), 0o600))

	_, err := loadToolRetirements(path)
	if err == nil {
		t.Fatal("expected duplicate retired tool name to be refused")
	}
	if !strings.Contains(err.Error(), "duplicate") || !strings.Contains(err.Error(), "old_tool") {
		t.Fatalf("duplicate retirement error = %v, want mention of duplicate old_tool", err)
	}
}
