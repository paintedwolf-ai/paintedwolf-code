package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestShellVocabularyRendersEveryListInOrder(t *testing.T) {
	vocabulary := contribution.Shell()
	platforms, err := desktopPlatforms(contribution.OSInterceptedChords())
	testutil.FailErr(t, "resolve desktop platforms", err)
	raw, err := renderShellVocabulary(vocabulary, platforms)
	testutil.FailErr(t, "render shell vocabulary", err)
	body := string(raw)
	for _, list := range [][]string{
		vocabulary.Views, vocabulary.FocusRegions, vocabulary.WorkspaceKinds, vocabulary.LineLayouts,
		vocabulary.ContextFeatures, vocabulary.SettingsSections, vocabulary.NavigateDestinations,
		vocabulary.CommandScopes, vocabulary.ChordModifiers, platforms,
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
	platforms, err := desktopPlatforms(contribution.OSInterceptedChords())
	testutil.FailErr(t, "resolve desktop platforms", err)
	vocabulary.FocusRegions = []string{"filesTree", "files-tree"}
	if _, err := renderShellVocabulary(vocabulary, platforms); err == nil {
		t.Fatal("ambiguous focus region constants accepted")
	}
}

func TestDesktopPlatformsRequireExactShortcutCoverage(t *testing.T) {
	t.Parallel()
	hosts := hostos.Platforms()
	if len(hosts) == 0 {
		t.Fatal("no desktop targets")
	}
	policies := map[string][]string{}
	var want []string
	for _, host := range hosts {
		want = append(want, string(host))
		policies[string(host)] = nil
	}
	got, err := desktopPlatforms(policies)
	testutil.FailErr(t, "accept explicit empty reservations", err)
	if !slices.Equal(got, want) {
		t.Fatalf("platform order %v, want %v", got, want)
	}
	for _, name := range want {
		missing := maps.Clone(policies)
		delete(missing, name)
		if _, err := desktopPlatforms(missing); err == nil {
			t.Fatalf("accepted omitted policy for %q", name)
		}
		missing[string(hostos.CatalogUnsupported)] = nil
		if _, err := desktopPlatforms(missing); err == nil {
			t.Fatalf("accepted unsupported platform in place of %q", name)
		}
	}
	policies[string(hostos.CatalogUnsupported)] = nil
	if _, err := desktopPlatforms(policies); err == nil {
		t.Fatal("accepted additional policy for unsupported platform")
	}
}
