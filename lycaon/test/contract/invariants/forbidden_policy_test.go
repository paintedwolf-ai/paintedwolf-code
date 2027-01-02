package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
)

func TestSecurityAndSessionSites(t *testing.T) {
	t.Parallel()
	for _, tc := range []argumentCase{
		{
			"detection-pack-matcher-ignores-equivalents", "internal/detectionpack/matcher.go",
			"package detectionpack\nfunc probe(p Pack) { _ = p.$ }\n", "Equivalents", "Rules", 2, map[string]string{
				"lycaon/internal/detectionpack/pack.go":      "package detectionpack\ntype Pack struct{ Equivalents, Rules []string }\n",
				"lycaon/internal/detectionpack/selection.go": "package detectionpack\n",
				"lycaon/internal/detectionpack/rule.go":      "package detectionpack\n",
			},
		}, {
			"settings-adds-no-command-matchers", "internal/settings/check.go",
			`package settings
import "strings"
func MatchCommandPattern() {}
func probe(command, label string) bool { return strings.HasPrefix($, "git") }
`, "command", "label", 4, nil,
		}, {
			"gate-layer-branches-on-machine-state-not-prose", "internal/gate/check.go",
			"package gate\nimport \"strings\"\nfunc probe(input string) bool { return strings.Contains(input, \"$\") }\n",
			"permission denied", "EACCES", 3,
			policyPackages("conditions", "confine", "guidance", "hitl", "llm/providers", "mcp", "oar", "secretmint", "settings", "toolexecution", "toolhost", "tools"),
		},
	} {
		tc.run(t, tc.rule)
	}
	for _, method := range []string{"Match", "MatchCovering"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			tc := argumentCase{
				"sensitive-path-classification-has-one-source", "internal/sensitivepath/check.go",
				`package sensitivepath
type Catalog struct{}
func (*Catalog) Match(string) {}
func (*Catalog) MatchCovering(string) {}
func (*Catalog) ClassifyResolved(string) {}
func probe(c *Catalog) { c.$("file") }
`, method, "ClassifyResolved", 6, nil,
			}
			tc.check(t)
		})
	}
	t.Run("publication", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"compaction-has-one-writer", "internal/session/history/view.go",
			`package history
type Service struct{}
func (Service) writeCompactionView() {}
func (Service) readCompactionView() {}
func probe(s Service) { s.$() }
`, "writeCompactionView", "readCompactionView", 5, nil,
		}
		tc.checkKey(t, forbiddencalls.Family, "internal/session/history.probe")
	})
	for _, tc := range []argumentCase{
		{
			"approvals-have-one-mint-seam", "internal/app/ask.go",
			`package app
import ("github.com/lycaon/lycaon/internal/hitl"; "github.com/lycaon/lycaon/pkg/api")
func probe() { _ = hitl.CheckpointRequest{Kind: api.$} }
`, "CheckpointKindToolApproval", "CheckpointKindReview", 3, map[string]string{
				"lycaon/internal/hitl/kind.go": "package hitl\ntype CheckpointRequest struct{ Kind int }\n",
				"lycaon/pkg/api/kind.go":       "package api\nconst (CheckpointKindToolApproval = iota; CheckpointKindReview)\n",
			},
		}, {
			"exec-command-runner-has-no-package-manager-special-cases", "internal/exec/env.go",
			"package exec\nconst key = \"$\"\n", "NPM_CONFIG", "TMPDIR", 2, policyPackages("hostcmd"),
		}, {
			"installed-helper-suite-is-not-a-security-journey", "test/security/check_test.go",
			"package security\nconst suite = \"$\"\n", "installedhelper", "http", 2, map[string]string{"lycaon/internal/app/app.go": "package app\n"},
		},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			tc.checkKey(t, forbiddencalls.Family, tc.file)
		})
	}
}

// Every directory selected by a rule needs at least one Go file.
func policyPackages(dirs ...string) map[string]string {
	files := map[string]string{}
	for _, dir := range dirs {
		files["lycaon/internal/"+dir+"/package.go"] = "package scope\n"
	}
	return files
}

func TestGuidanceSites(t *testing.T) {
	t.Parallel()
	t.Run("emission", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"guidance-no-inline-emission", "internal/coordinator/kick/emission.go",
			`package kick
type KickEngine struct{}
func (KickEngine) QueuePendingGuidance() {}
func (KickEngine) QueueHint() {}
func probe(k KickEngine) { k.$() }
`, "QueuePendingGuidance", "QueueHint", 5, map[string]string{
				"lycaon/internal/guidance/nudge.go":                           "package guidance\nfunc FormatCoordinatorNudge() {}\n",
				"lycaon/config/packs/painted-wolf/platform/policy/PROBE.yaml": "message: Probe\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, "QueuePendingGuidance")
	})
	t.Run("hint", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"tool-envelope-no-inline-hint-consts", "internal/scan/hints.go",
			"package scan\nconst result$ = \"No matches\"\n", "Hint", "Label", 2, map[string]string{
				"lycaon/internal/guidance/hint.go":   "package guidance\nfunc EnvelopeHintMessage() {}\n",
				"lycaon/internal/repomap/repomap.go": "package repomap\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":<package>")
	})
	t.Run("copy", func(t *testing.T) {
		t.Parallel()
		const message = "Select an existing workspace before editing files in this repository."
		tc := argumentCase{
			"production-go-holds-no-catalog-copy", "internal/app/message.go",
			"package app\nconst message = \"$\"\n", message, "Choose a workspace", 2,
			map[string]string{"lycaon/config/packs/help.md": message + "\n"},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
	for _, tc := range []argumentCase{
		{
			"mcp-error-bridge-reads-codes", "internal/mcp/call_envelope.go",
			"package mcp\nimport \"strings\"\nfunc probe() { _ = strings.$ }\n",
			"Contains", "TrimSpace", 3, nil,
		}, {
			"no-error-text-parsing-in-coordinator-packages", "internal/session/error.go",
			`package session
import "strings"
func probe(err error, tag string) bool { return strings.Contains($, "timeout") }
`, "err.Error()", "tag", 3, policyPackages("coordinator/loopwake", "workflow"),
		},
	} {
		tc.run(t, tc.rule)
	}
}
