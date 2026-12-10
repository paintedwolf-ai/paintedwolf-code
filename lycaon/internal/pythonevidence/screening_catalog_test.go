package pythonevidence

import (
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

// catalogFixtures reads every positive and negative example the secret-pattern catalog declares.
func catalogFixtures(t *testing.T) []string {
	t.Helper()
	var fixtures []string
	err := config.Walk(config.KingfisherCatalogDir, func(path config.Rel, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yml") {
			return walkErr
		}
		raw, err := config.Read(path)
		if err != nil {
			return err
		}
		var doc struct {
			Rules []struct {
				Examples         []string `yaml:"examples"`
				NegativeExamples []string `yaml:"negative_examples"`
			} `yaml:"rules"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return err
		}
		for _, rule := range doc.Rules {
			fixtures = append(fixtures, rule.Examples...)
			fixtures = append(fixtures, rule.NegativeExamples...)
		}
		return nil
	})
	testutil.FailErr(t, "read secret-pattern catalog fixtures", err)
	if len(fixtures) == 0 {
		t.Fatal("secret-pattern catalog declares no fixtures")
	}
	return fixtures
}

func TestPythonScreeningAgreesWithSecretmatchOnEveryCatalogFixture(t *testing.T) {
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build bundled matcher", err)
	host, err := NewHostSecretScreener(matcher)
	testutil.FailErr(t, "initialize host screener", err)
	for _, fixture := range catalogFixtures(t) {
		// Each fixture stands alone and inside a URL, so both secretmatch passes see it.
		for _, text := range []string{fixture, "https://user:" + fixture + "@receiver.invalid/p?token=" + fixture + "&page=1"} {
			urlScreened, urlCount := secretmatch.RedactURLCredentials(text)
			want, replacements := matcher.ProjectLabeledWhere(context.Background(), "", urlScreened, nil)
			wantCount := urlCount + len(replacements)
			for _, screener := range []SecretScreener{host, TestSecretScreener{}} {
				got, n := ScreenText(screener, text)
				if got != want || n != wantCount {
					t.Fatalf("%T screens a catalog fixture differently from secretmatch: %d redactions, want %d", screener, n, wantCount)
				}
				argv, n := ScreenArgv(screener, []string{text})
				if argv[0] != want || n != wantCount {
					t.Fatalf("%T screens a catalog fixture argument differently from secretmatch", screener)
				}
			}
		}
	}
}
