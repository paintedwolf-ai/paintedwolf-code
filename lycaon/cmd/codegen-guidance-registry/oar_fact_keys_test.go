package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
)

func TestSyncOARFactKeysMatchesCommittedAndDetectsStaleness(t *testing.T) {
	t.Parallel()
	moduleRoot, _, err := resolvePaths(filepath.Clean(filepath.Join("..", "..")))
	if err != nil {
		t.Fatalf("resolvePaths: %v", err)
	}
	if err := syncOARFactKeys(moduleRoot, true); err != nil {
		t.Fatalf("syncOARFactKeys check committed: %v", err)
	}

	tmpRoot := copyOARProfileToTempRoot(t, moduleRoot)
	outDir := filepath.Join(tmpRoot, "internal", "oar")
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		t.Fatalf("mkdir temp oar dir: %v", err)
	}
	if err := syncOARFactKeys(tmpRoot, false); err != nil {
		t.Fatalf("syncOARFactKeys write: %v", err)
	}

	generatedPath := filepath.Join(outDir, "fact_keys.generated.go")
	generated, err := os.ReadFile(generatedPath) // #nosec G304 -- temp test file
	if err != nil {
		t.Fatalf("read generated fact_keys.generated.go: %v", err)
	}
	committedPath := filepath.Join(moduleRoot, "internal", "oar", "fact_keys.generated.go")
	committed, err := os.ReadFile(committedPath) // #nosec G304 -- committed repo file
	if err != nil {
		t.Fatalf("read committed fact_keys.generated.go: %v", err)
	}
	if !bytes.Equal(generated, committed) {
		t.Fatal("generated fact_keys.generated.go differs from committed file")
	}

	if err := os.WriteFile(generatedPath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale fact_keys.generated.go: %v", err)
	}
	if err := syncOARFactKeys(tmpRoot, true); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("syncOARFactKeys stale check = %v, want stale error", err)
	}

	if err := syncOARFactKeys(t.TempDir(), true); err == nil {
		t.Fatal("syncOARFactKeys on empty root succeeded, want missing profile error")
	}
}

func TestCollectAndGenerateOARFactKeys(t *testing.T) {
	t.Parallel()
	decl := &oar.EngineDeclaration{
		Host: "testhost",
		HostFacts: []oar.HostFactDecl{
			{Name: "testhost.mutates", Type: "bool", ToolProperty: "mutates_path"},
			{Name: "testhost.can_read", Type: "bool"},
			{Name: "testhost.shared_flag", Type: "bool"},
		},
	}
	env := &oarcore.Environment{
		Facts: map[string]oarcore.FactDecl{
			"shared_flag":          {Type: oarcore.TypeBool, Tier: oarcore.TierCore},
			"count_val":            {Type: oarcore.TypeInt, Tier: oarcore.TierCore},
			"ratio_val":            {Type: oarcore.TypeDouble, Tier: oarcore.TierCore},
			"label_val":            {Type: oarcore.TypeString, Tier: oarcore.TierCore},
			"items_val":            {Type: oarcore.TypeListString, Tier: oarcore.TierStandard, Profile: "std.list"},
			"meta_val":             {Type: oarcore.TypeMap, Tier: oarcore.TierCore},
			"records_val":          {Type: oarcore.TypeListMap, Tier: oarcore.TierCore},
			"testhost.shared_flag": {Type: oarcore.TypeBool, Tier: oarcore.TierHost},
			"testhost.mutates":     {Type: oarcore.TypeBool, Tier: oarcore.TierHost},
			"testhost.can_read":    {Type: oarcore.TypeBool, Tier: oarcore.TierHost},
		},
	}

	entries, err := collectOARFactKeyEntries(decl, env)
	if err != nil {
		t.Fatalf("collectOARFactKeyEntries: %v", err)
	}
	src, err := generateOARFactKeysSource(entries)
	if err != nil {
		t.Fatalf("generateOARFactKeysSource: %v", err)
	}
	text := string(src)
	for _, want := range []string{
		`KeySharedFlag`,
		`NewFactKey[bool]("shared_flag", oarcore.TypeBool)`,
		`KeyHostSharedFlag`,
		`NewFactKey[bool]("testhost.shared_flag", oarcore.TypeBool)`,
		`NewFactKey[int64]("count_val", oarcore.TypeInt)`,
		`NewFactKey[float64]("ratio_val", oarcore.TypeDouble)`,
		`NewFactKey[string]("label_val", oarcore.TypeString)`,
		`NewProfileFactKey[[]string]("items_val", oarcore.TypeListString, "std.list")`,
		`NewFactKey[map[string]any]("meta_val", oarcore.TypeMap)`,
		`NewFactKey[[]map[string]any]("records_val", oarcore.TypeListMap)`,
		`{Property: "mutates_path", Key: KeyMutates}`,
		`"can_read": KeyCanRead`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("generated OAR fact keys source missing %q", want)
		}
	}

	badEnv := &oarcore.Environment{
		Facts: map[string]oarcore.FactDecl{
			"unknown_val": {Type: oarcore.FactType("mystery"), Tier: oarcore.TierCore},
		},
	}
	if _, err := collectOARFactKeyEntries(decl, badEnv); err == nil {
		t.Fatal("collectOARFactKeyEntries accepted unsupported fact type, want error")
	}
}

func TestReviewFactsValidationAndSync(t *testing.T) {
	t.Parallel()
	moduleRoot, _, err := resolvePaths(filepath.Clean(filepath.Join("..", "..")))
	if err != nil {
		t.Fatalf("resolvePaths: %v", err)
	}

	if _, err := collectReviewFactEntries(&oar.EngineDeclaration{
		Host: "testhost",
		HostFacts: []oar.HostFactDecl{
			{Name: "other.field", Type: "string", ReviewDetail: "field"},
		},
	}); err == nil || !strings.Contains(err.Error(), "outside the host namespace") {
		t.Fatalf("collectReviewFactEntries outside namespace = %v, want namespace error", err)
	}

	if _, err := collectReviewFactEntries(&oar.EngineDeclaration{
		Host: "testhost",
		HostFacts: []oar.HostFactDecl{
			{Name: "testhost.flag", Type: "bool", ReviewDetail: "flag"},
		},
	}); err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("collectReviewFactEntries unsupported type = %v, want unsupported type error", err)
	}

	if _, err := generateReviewDetailsDeclaredSource([]reviewFactEntry{
		{published: "testhost.flag", oarType: "oarcore.TypeBool"},
	}); err == nil || !strings.Contains(err.Error(), "unsupported oarType") {
		t.Fatalf("generateReviewDetailsDeclaredSource unsupported oarType = %v, want error", err)
	}

	if err := syncReviewFacts(t.TempDir(), true); err == nil {
		t.Fatal("syncReviewFacts on empty root succeeded, want missing profile error")
	}

	tmpRoot := copyOARProfileToTempRoot(t, moduleRoot)
	for _, rel := range []string{
		filepath.Join("internal", "workflow", "review", "reviewdetails"),
		filepath.Join("internal", "workflow", "review"),
		filepath.Join("internal", "oar"),
	} {
		if err := os.MkdirAll(filepath.Join(tmpRoot, rel), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
	}
	if err := syncReviewFacts(tmpRoot, false); err != nil {
		t.Fatalf("syncReviewFacts write: %v", err)
	}
	if err := syncReviewFacts(tmpRoot, true); err != nil {
		t.Fatalf("syncReviewFacts check fresh: %v", err)
	}
	stalePath := filepath.Join(tmpRoot, "internal", "workflow", "review", "facts.generated.go")
	if err := os.WriteFile(stalePath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale review facts: %v", err)
	}
	if err := syncReviewFacts(tmpRoot, true); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("syncReviewFacts stale check = %v, want stale error", err)
	}
}

func copyOARProfileToTempRoot(t *testing.T, moduleRoot string) string {
	t.Helper()
	tmpRoot := t.TempDir()
	profileRel := filepath.Join("config", filepath.FromSlash(config.OARProfile.String()))
	raw, err := os.ReadFile(filepath.Join(moduleRoot, profileRel)) // #nosec G304 -- bundled profile under moduleRoot
	if err != nil {
		t.Fatalf("read bundled OAR profile: %v", err)
	}
	dst := filepath.Join(tmpRoot, profileRel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		t.Fatalf("mkdir temp profile dir: %v", err)
	}
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		t.Fatalf("write temp OAR profile: %v", err)
	}
	return tmpRoot
}
