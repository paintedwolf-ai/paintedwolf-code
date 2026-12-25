package confine

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A catalog entry covers what it names and nothing beside, above or below it.
func TestHarmlessRefusalCoversOnlyItsTargets(t *testing.T) {
	const document = `version: 1
refusals:
  - reason: r
    operation: op
    targets: [/a.b/c, /n/<number>/x, /p/pre_*, "**/any.name"]
`
	catalog, err := parseHarmlessRefusals([]byte(document))
	testutil.FailErr(t, "parse", err)
	for target, covered := range map[string]bool{
		"/a.b/c": true, "/n/12/x": true, "/p/pre_1": true, "any.name": true, "/d/e/any.name": true,
		"": false, "/a.b/c/d": false, "/a.b": false, "/aXb/c": false, "/n/1a/x": false, "/n//x": false,
		"/p/pre_": false, "/p/pre_1/below": false, "/x/p/pre_1": false, "xany.name": false,
		"any.name/below": false, "/a.b/c\n": false,
	} {
		if got := catalog.covers("op", target); got != covered {
			t.Errorf("covers(%q) = %v", target, got)
		}
		if catalog.covers("other", target) {
			t.Errorf("another operation covers %q", target)
		}
	}
}

func TestHarmlessRefusalsRejectUnclearEntries(t *testing.T) {
	const head = "version: 1\nrefusals:\n  - "
	for name, document := range map[string]string{
		"version":       "version: 2\nrefusals: []\n",
		"no reason":     head + "operation: op\n    targets: [/a]\n",
		"no operation":  head + "reason: r\n    targets: [/a]\n",
		"no target":     head + "reason: r\n    operation: op\n",
		"relative":      head + "reason: r\n    operation: op\n    targets: [a/b]\n",
		"everything":    head + "reason: r\n    operation: op\n    targets: [\"**/\"]\n",
		"inner any":     head + "reason: r\n    operation: op\n    targets: [/a/**/b]\n",
		"unknown field": head + "reason: r\n    operation: op\n    targets: [/a]\n    allow: true\n",
	} {
		if _, err := parseHarmlessRefusals([]byte(document)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
