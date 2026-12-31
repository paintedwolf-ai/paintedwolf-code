package oar

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/oarcopy"

	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

func TestPortablePackIsPortable(t *testing.T) {
	ensureCatalog(t)
	dir := filepath.Join(configlayout.FindModuleRoot(), "config", "oar-portable-pack")
	rules, err := loadPortablePackRules(dir)
	testutil.FailErr(t, "load portable pack", err)
	if len(rules) == 0 {
		t.Fatal("portable pack loaded no rules")
	}
	for _, r := range rules {
		rep := lintPortability(r)
		if !rep.Portable {
			t.Errorf("%s is not portable: host_anchor=%q host_facts=%v", r.Qualified(), rep.HostAnchor, rep.HostFacts)
		}
	}
	failed, count, err := runPortablePackFixtures(context.Background(), dir, rules)
	testutil.FailErr(t, "run pack fixtures", err)
	if count == 0 {
		t.Fatal("portable pack carries no fixtures")
	}
	for id, reason := range failed {
		t.Errorf("fixture %s: %s", id, reason)
	}
}

func TestPortablePackDetectsYAMLPredicateMutation(t *testing.T) {
	ensureCatalog(t)
	srcDir := filepath.Join(configlayout.FindModuleRoot(), "config", "oar-portable-pack")
	tmpDir := t.TempDir()
	copyTree(t, srcDir, tmpDir)

	repeatPath := filepath.Join(tmpDir, "repeat-call.yaml")
	raw, err := os.ReadFile(repeatPath)
	testutil.FailErr(t, "read repeat-call.yaml", err)
	mutated := strings.Replace(string(raw), "same_call_run >= 2", "same_call_run >= 999", 1)
	if mutated == string(raw) {
		t.Fatal("expected repeat-call.yaml to contain same_call_run >= 2")
	}
	testutil.FailErr(t, "write mutated repeat-call.yaml", os.WriteFile(repeatPath, []byte(mutated), 0o600))

	rules, err := loadPortablePackRules(tmpDir)
	testutil.FailErr(t, "load mutated portable pack", err)
	failed, count, err := runPortablePackFixtures(context.Background(), tmpDir, rules)
	testutil.FailErr(t, "run mutated pack fixtures", err)
	if count == 0 {
		t.Fatal("mutated portable pack ran no fixtures")
	}
	if _, ok := failed["repeat-call-block"]; !ok {
		t.Fatalf("expected repeat-call-block to fail after YAML-only predicate mutation, got failures=%v", failed)
	}
}

func loadPortablePackRules(dir string) ([]*Rule, error) {
	profileRaw, err := os.ReadFile(filepath.Join(dir, "profile.yaml"))
	if err != nil {
		return nil, err
	}
	var profileMap AnchorProfileMap
	if err := yaml.Unmarshal(profileRaw, &profileMap); err != nil {
		return nil, err
	}
	decl := &EngineDeclaration{
		Host: "example", ProfileMap: profileMap, Profiles: []string{oarcopy.ProfileFilesystem, oarcopy.ProfileContentSafety, oarcopy.ProfileMCP},
		Window: 16, ExpressionNodesMax: 256,
		Detectors: []string{"detector://noop", "detector://error", "detector://fixture"},
	}
	if _, err := decl.Environment(); err != nil {
		return nil, err
	}
	l, err := NewLoader("")
	if err != nil {
		return nil, err
	}
	l.SetDetectors(corpusReservedDetectors())
	l.SetDeclaration(decl)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var rules []*Rule
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".yaml") || name == "profile.yaml" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		loaded, err := l.loadPortableYAML(raw)
		if err != nil {
			return nil, err
		}
		rules = append(rules, loaded...)
	}
	return rules, nil
}

func runPortablePackFixtures(ctx context.Context, dir string, rules []*Rule) (map[string]string, int, error) {
	fixtures, err := LoadFixturesDir(filepath.Join(dir, "fixtures"))
	if err != nil {
		return nil, 0, err
	}
	if err := ValidateUniqueFixtureIDs(fixtures); err != nil {
		return nil, 0, err
	}
	idx, err := NewAdmittedRuleIndex(rules)
	if err != nil {
		return nil, 0, err
	}
	runner, err := NewConformanceRunner("")
	if err != nil {
		return nil, 0, err
	}
	failed := map[string]string{}
	for _, fx := range fixtures {
		bound, _, err := idx.BindFixture(fx)
		if err != nil {
			failed[fixtureName(fx)] = err.Error()
			continue
		}
		if err := runner.RunFixture(ctx, bound); err != nil {
			failed[fixtureName(fx)] = err.Error()
		}
	}
	return failed, len(fixtures), nil
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	testutil.FailErr(t, "copy tree", err)
}

func (l *Loader) loadPortableYAML(raw []byte) ([]*Rule, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var out []*Rule
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if len(doc) == 0 {
			continue
		}
		id, _ := doc["id"].(string)
		if strings.TrimSpace(id) == "" {
			continue
		}
		rule, _, err := l.parseRule(id, doc)
		if err != nil {
			return nil, err
		}
		if rule == nil {
			continue
		}
		out = append(out, rule)
	}
	return out, nil
}
