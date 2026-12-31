package scantest_test

import (
	"errors"
	"io/fs"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
)

func TestValidateRuleFile(t *testing.T) {
	for name, want := range map[string]string{
		"valid.yaml":             "",
		"bad-id.yaml":            "must match lycaon.",
		"info-severity.yaml":     "severity must be ERROR or WARNING",
		"missing-languages.yaml": "missing languages",
	} {
		t.Run(name, func(t *testing.T) {
			err := scantest.ValidateRuleFile(filepath.Join("testdata", name))
			if want == "" {
				testutil.FailErr(t, "validate rule file", err)
			} else if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("rule file = %v, want refusal %q", err, want)
			}
		})
	}
}

func TestCollectRuleIDsFromDirAndProvenance(t *testing.T) {
	ids, err := scantest.CollectRuleIDsFromDir("testdata")
	testutil.FailErr(t, "CollectRuleIDsFromDir failed", err)
	if want := map[string]string{
		"not-lycaon.prefix":         filepath.Join("testdata", "bad-id.yaml"),
		"lycaon.shell.test-info":    filepath.Join("testdata", "info-severity.yaml"),
		"lycaon.shell.test-no-lang": filepath.Join("testdata", "missing-languages.yaml"),
		"lycaon.shell.test-valid":   filepath.Join("testdata", "valid.yaml"),
	}; !maps.Equal(ids, want) {
		t.Fatalf("collected rule ids = %v, want %v", ids, want)
	}
	if _, err := scantest.LoadRuleFile(filepath.Join("testdata", "does-not-exist.yaml")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file = %v", err)
	}
	if err := scantest.ValidateRuleFile(filepath.Join("testdata", "does-not-exist.yaml")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file = %v", err)
	}
	cfg, err := scantest.LoadRulesProvenance()
	testutil.FailErr(t, "LoadRulesProvenance failed", err)
	if cfg == nil || len(cfg.Vendors) == 0 {
		t.Fatalf("LoadRulesProvenance = %+v", cfg)
	}
}
