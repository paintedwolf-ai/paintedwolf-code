package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestShellVocabularyRendersEveryListInOrder(t *testing.T) {
	vocabulary := contribution.Shell()
	raw, err := renderShellVocabulary(vocabulary)
	testutil.FailErr(t, "render shell vocabulary", err)
	body := string(raw)
	for _, list := range [][]string{
		vocabulary.Views, vocabulary.FocusRegions, vocabulary.WorkspaceKinds, vocabulary.LineLayouts,
		vocabulary.ContextFeatures, vocabulary.SettingsSections, vocabulary.NavigateDestinations,
		vocabulary.CommandScopes, vocabulary.ChordModifiers,
	} {
		var literal strings.Builder
		for _, value := range list {
			literal.WriteString("  " + strconv.Quote(value) + ",\n")
		}
		if !strings.Contains(body, "[\n"+literal.String()+"];") {
			t.Errorf("rendered vocabulary lacks the ordered list %v", list)
		}
	}
	committed, err := os.ReadFile(filepath.Join(configlayout.FindModuleRoot(), "..", "lycaon-den", "shared", "shell-vocabulary.generated.ts"))
	testutil.FailErr(t, "read committed shell vocabulary", err)
	if string(committed) != body {
		t.Fatal("committed shell vocabulary is stale — run ./task codegen:contribution-facts")
	}
}

func TestShellVocabularyRefusesAmbiguousDeclarations(t *testing.T) {
	vocabulary := contribution.Shell()
	vocabulary.FocusRegions = []string{"filesTree", "files-tree"}
	if _, err := renderShellVocabulary(vocabulary); err == nil {
		t.Fatal("ambiguous focus region constants accepted")
	}
}
