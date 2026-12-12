package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGeneratedCatalogMatchesItsSource(t *testing.T) {
	if err := run(filepath.Join("..", ".."), true); err != nil {
		testutil.FailErr(t, "run failed", err)
	}
	root := t.TempDir()
	source, err := os.ReadFile(filepath.Join("..", "..", catalogSource))
	testutil.FailErr(t, "read file", err)
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(catalogSource)), 0o750); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(root, catalogSource), source, 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := run(root, true); err == nil {
		t.Fatal("a missing generated catalog passed the check")
	}
	if err := run(root, false); err != nil {
		testutil.FailErr(t, "run failed", err)
	}
	if err := run(root, true); err != nil {
		t.Fatalf("a freshly generated catalog is stale: %v", err)
	}
}

// Each document breaks one rule the generator enforces.
func TestCompileRefusesInconsistentDeclarations(t *testing.T) {
	const valid = `version: 1
version_patterns:
  semver: 'v?(\d+\.\d+)'
toolchains:
  - id: node
    languages: [javascript]
    cache_environment: {NODE_TEST_CACHE: node}
    opt_out_environment: {NODE_TEST_OPT_OUT: "1"}
    home_environment: NODE_TEST_HOME
    residual_state:
      - {base: user_config, path: node/state, reason: written on every run}
    version_probe: {executable: node, args: [--version], pattern: semver}
`
	if _, err := compile([]byte(valid)); err != nil {
		t.Fatalf("valid catalog refused: %v", err)
	}
	for name, edit := range map[string][2]string{
		"version":             {"version: 1", "version: 2"},
		"unknown field":       {"    languages:", "    unknown: x\n    languages:"},
		"missing id":          {"id: node", "id: ''"},
		"probe not the id":    {"executable: node", "executable: nodejs"},
		"manager executable":  {"id: node", "id: npm"},
		"no args":             {"args: [--version]", "args: []"},
		"unknown pattern":     {"pattern: semver", "pattern: other"},
		"no capture":          {`'v?(\d+\.\d+)'`, `'v?\d+'`},
		"unused pattern":      {"  semver:", "  spare: 'x(y)'\n  semver:"},
		"no languages":        {"languages: [javascript]", "languages: []"},
		"unknown language":    {"languages: [javascript]", "languages: [JavaScript]"},
		"variable name":       {"NODE_TEST_CACHE", "NODE-TEST-CACHE"},
		"cache escapes":       {"NODE_TEST_CACHE: node", "NODE_TEST_CACHE: ../node"},
		"empty opt-out":       {`NODE_TEST_OPT_OUT: "1"`, `NODE_TEST_OPT_OUT: ""`},
		"declared twice":      {"NODE_TEST_HOME", "NODE_TEST_CACHE"},
		"startup writes home": {"    home_environment: NODE_TEST_HOME", "    startup_writes_home: true"},
		"residual reason":     {"reason: written on every run", "reason: ' '"},
		"residual base":       {"base: user_config", "base: home"},
		"residual absolute":   {"path: node/state", "path: /node/state"},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(valid, edit[0]) {
				t.Fatalf("fixture lacks %q", edit[0])
			}
			if _, err := compile([]byte(strings.Replace(valid, edit[0], edit[1], 1))); err == nil {
				t.Fatal("inconsistent catalog compiled")
			}
		})
	}
}
