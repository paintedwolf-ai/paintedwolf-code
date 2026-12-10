package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

const identityKeySource = `package identitykey

import "errors"

type Key string

func Of(parts ...string) (Key, error) {
	if len(parts) == 0 || parts[0] == "" {
		return "", errors.New("empty")
	}
	return Key(parts[0]), nil
}
`

func identityKeyTree(user string) map[string]string {
	return map[string]string{
		"lycaon/internal/identitykey/identitykey.go": identityKeySource,
		"lycaon/internal/grants/grants.go":           user,
	}
}

func TestIdentityKeysFailClosed(t *testing.T) {
	t.Parallel()
	const header = "package grants\n\nimport \"github.com/lycaon/lycaon/internal/identitykey\"\n\n"
	clean := identityKeyTree(header + "func chat(id string) (identitykey.Key, error) { return identitykey.Of(id) }\n")
	rule := invariantstest.Rule(t, failclosed.Family, "identity-keys-refuse-empty-parts")
	failureModes{
		rule:  rule,
		clean: clean,
		// A constant fallback is one bucket every chatless session shares.
		seeded: identityKeyTree(header + "func chat(id string) identitykey.Key {\n\tkey, err := identitykey.Of(id)\n\tif err != nil {\n\t\treturn \"shared\"\n\t}\n\treturn key\n}\n"),
		renamed: map[string]string{
			"lycaon/internal/principalkey/key.go": identityKeySource,
			"lycaon/internal/grants/grants.go":    "package grants\n",
		},
		// No function returns a key: the selection is empty.
		empty:           tree(identityKeyTree("package grants\n")),
		unreadable:      rule,
		unreadableFiles: invariantstest.With(clean, map[string]string{"lycaon/internal/grants/broken.go": "package grants\n\nfunc broken( {\n"}),
	}.run(t)
}

const securityPaths = `package config

type Rel string

const (
	StockPacks   Rel = "packs/painted-wolf"
	SecurityHost     = StockPacks + "/security/host"
	AskTriggers      = SecurityHost + "/ask-triggers"
)
`

const overlaySource = "package securityoverlay\n\nfunc Union[T comparable](bundled []T, layers ...[]T) []T { return bundled }\n"

func overlayTree(loader string) map[string]string {
	return map[string]string{
		"lycaon/config/paths.go":                             securityPaths,
		"lycaon/internal/securityoverlay/securityoverlay.go": overlaySource,
		"lycaon/internal/asks/asks.go":                       loader,
	}
}

func TestSecurityOverlaysFailClosed(t *testing.T) {
	t.Parallel()
	const header = "package asks\n\nimport (\n\t\"os\"\n\n\t\"github.com/lycaon/lycaon/config\"\n\t\"github.com/lycaon/lycaon/internal/securityoverlay\"\n)\n\n"
	clean := overlayTree(header + "func load(dir string) []string {\n\tdevice, _ := os.ReadFile(dir)\n\treturn securityoverlay.Union([]string{string(config.AskTriggers)}, []string{string(device)})\n}\n")
	rule := invariantstest.Rule(t, failclosed.Family, "security-overlays-only-tighten")
	// The production exemptions name packages the fixture tree does not hold.
	rule.Exempt = nil
	failureModes{
		rule:  rule,
		clean: clean,
		// The overlay replaces the bundled catalog instead of merging through securityoverlay.
		seeded: overlayTree("package asks\n\nimport (\n\t\"os\"\n\n\t\"github.com/lycaon/lycaon/config\"\n)\n\n" +
			"func load(dir string) []string {\n\tdevice, err := os.ReadFile(dir)\n\tif err == nil {\n\t\treturn []string{string(device)}\n\t}\n\treturn []string{string(config.AskTriggers)}\n}\n"),
		renamed: map[string]string{
			"lycaon/config/paths.go":           securityPaths,
			"lycaon/internal/overlay/merge.go": "package overlay\n",
		},
		// Nothing reads a bundled security catalog and host files: the selection is empty.
		empty:           tree(overlayTree("package asks\n")),
		unreadable:      rule,
		unreadableFiles: invariantstest.With(clean, map[string]string{"lycaon/internal/asks/broken.go": "package asks\n\nfunc broken( {\n"}),
	}.run(t)
}
