package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReviewFactPublicationAndExtractionChangeTogether(t *testing.T) {
	t.Parallel()
	module := configlayout.FindModuleRoot()
	rel := filepath.Join("config", filepath.FromSlash(config.OARProfile.String()))
	raw, err := os.ReadFile(filepath.Join(module, rel))
	testutil.FailErr(t, "read stock profile", err)
	decl, err := oar.ParseEngineDeclarationShape(raw)
	testutil.FailErr(t, "parse stock profile", err)
	root := t.TempDir()
	input := filepath.Join(root, rel)
	outputs := []string{
		filepath.Join(root, "internal", "workflow", "review", "facts.generated.go"),
		filepath.Join(root, "internal", "oar", "review_bindings.generated.go"),
	}
	testutil.FailErr(t, "create profile directory", os.MkdirAll(filepath.Dir(input), 0o750))
	testutil.FailErr(t, "write stock profile", os.WriteFile(input, raw, 0o600))
	if err := syncReviewFacts(root, true); err == nil {
		t.Fatal("accepted missing review outputs")
	}
	if _, err := os.Stat(filepath.Join(root, "internal")); !os.IsNotExist(err) {
		t.Fatalf("check changed the output tree, stat error %v", err)
	}
	testutil.FailErr(t, "generate", syncReviewFacts(root, false))
	testutil.FailErr(t, "check", syncReviewFacts(root, true))
	previous := map[string][]byte{}
	for _, path := range outputs {
		body, err := os.ReadFile(path)
		testutil.FailErr(t, "read initial output", err)
		previous[path] = body
	}
	// Change every published detail while retaining the declared fact names
	// and types. Both directions must use the new external mapping.
	for i := range decl.HostFacts {
		if decl.HostFacts[i].ReviewDetail != "" {
			decl.HostFacts[i].ReviewDetail = "renamed_" + decl.HostFacts[i].ReviewDetail
		}
	}
	updated, err := yaml.Marshal(decl)
	testutil.FailErr(t, "encode remapped profile", err)
	testutil.FailErr(t, "replace profile", os.WriteFile(input, updated, 0o600))
	if err := syncReviewFacts(root, true); err == nil {
		t.Fatal("accepted stale review mappings")
	}
	testutil.FailErr(t, "regenerate", syncReviewFacts(root, false))
	for _, path := range outputs {
		current, err := os.ReadFile(path)
		testutil.FailErr(t, "read updated output", err)
		if bytes.Equal(previous[path], current) {
			t.Fatalf("mapping change did not reach %s", path)
		}
		testutil.FailErr(t, "restore stale side", os.WriteFile(path, previous[path], 0o600))
		if err := syncReviewFacts(root, true); err == nil {
			t.Fatalf("accepted stale %s", path)
		}
		testutil.FailErr(t, "repair", syncReviewFacts(root, false))
		testutil.FailErr(t, "check repaired pair", syncReviewFacts(root, true))
	}
}
