package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

// Every form that makes a posture without the parser, beside one that may.
func TestPosturesComeFromTheParser(t *testing.T) {
	t.Parallel()
	const head = "package app\nimport \"github.com/lycaon/lycaon/internal/gate\"\n"
	for name, tc := range map[string]struct{ source, bad, good string }{
		"conversion":       {head + "func probe(token string) gate.Posture { return gate.$(token) }\n", "Posture", "Parsed"},
		"field":            {head + "func probe() gate.Decision { return gate.Decision{Posture: $} }\n", `"bogus"`, "gate.PostureStrict"},
		"assignment":       {head + "func probe(d *gate.Decision) { d.Posture = $ }\n", `"bogus"`, `""`},
		"argument":         {head + "func probe() { gate.Use($) }\n", `"bogus"`, "gate.PostureStrict"},
		"untyped constant": {head + "const token, known = \"bogus\", gate.PostureStrict; func probe() gate.Posture { return $ }\n", "token", "known"},
		"computed value":   {head + "func probe() gate.Posture { return $ }\n", `gate.PostureStrict + "er"`, "gate.PostureStrict"},
		"other platform":   {"//go:build plan9\n\n" + head + "func probe(token string) gate.Posture { return gate.$(token) }\n", "Posture", "Parsed"},
	} {
		tc := argumentCase{"approval-postures-come-from-the-parser", "internal/app/policy.go", tc.source, tc.bad, tc.good, 0, map[string]string{
			"lycaon/internal/app/app.go": "package app\n",
			"lycaon/internal/gate/gate.go": `package gate
type Posture string
type Decision struct{ Posture Posture }
const PostureStrict Posture = "strict"
func ParsePosture(string) Posture { return PostureStrict }
func Parsed(token string) Posture { return ParsePosture(token) }
func Use(Posture) {}
`,
		}}
		tc.line = 1 + strings.Count(tc.source[:strings.Index(tc.source, "$")], "\n")
		tc.run(t, name)
	}
}

// Every way to deny, beside a result that stays silent or asks.
func TestApprovalPlaneHasNoSystemDeny(t *testing.T) {
	t.Parallel()
	const head = "package client\nimport \"github.com/lycaon/lycaon/internal/hitl\"\n"
	for name, tc := range map[string]struct{ source, bad, good string }{
		"literal":        {head + "func probe() hitl.ApprovalResult { return hitl.ApprovalResult{Denied: $} }\n", "true", "false"},
		"by position":    {head + "func probe() hitl.ApprovalResult { return hitl.ApprovalResult{$, nil} }\n", "true", "false"},
		"assignment":     {head + "func probe(res *hitl.ApprovalResult) { res.$ = true }\n", "Denied", "Asks"},
		"computed value": {head + "func probe(blocked bool) hitl.ApprovalResult { return hitl.ApprovalResult{Denied: $} }\n", "blocked", "false"},
		"named constant": {head + "const yes, no = true, false; func probe(res *hitl.ApprovalResult) { res.Denied = $ }\n", "yes", "no"},
		"embedded":       {head + "type wrapped struct{ hitl.ApprovalResult }; func probe(res *wrapped) { res.$ = true }\n", "Denied", "Asks"},
		"address":        {head + "func probe(res *hitl.ApprovalResult) *bool { return &res.$ }\n", "Denied", "Asks"},
		"several values": {head + "func two() (bool, bool) { return true, true }; func probe(res *hitl.ApprovalResult) { res.$, _ = two() }\n", "Denied", "Asks"},
		"range":          {head + "func probe(res *hitl.ApprovalResult, all map[bool]int) { for res.$ = range all {} }\n", "Denied", "Asks"},
		"other platform": {"//go:build plan9\n\n" + head + "func probe() hitl.ApprovalResult { return hitl.ApprovalResult{Denied: $} }\n", "true", "false"},
	} {
		tc := argumentCase{"approval-plane-has-no-system-deny", "internal/client/policy.go", tc.source, tc.bad, tc.good, 0, map[string]string{
			"lycaon/internal/client/client.go": "package client\n",
			"lycaon/internal/gate/gate.go":     "package gate\ntype Verdict int\nconst (Ask Verdict = iota; Silent)\n",
			"lycaon/internal/hitl/result.go":   "package hitl\ntype ApprovalResult struct{ Denied bool; Decision *int; Asks bool }\n",
		}}
		if name == "by position" {
			tc.support["lycaon/internal/hitl/result.go"] = "package hitl\ntype ApprovalResult struct{ Denied bool; Decision *int }\n"
		}
		tc.line = 1 + strings.Count(tc.source[:strings.Index(tc.source, "$")], "\n")
		tc.run(t, name)
	}
}

func TestApprovalAndIdentitySites(t *testing.T) {
	t.Parallel()
	for _, tc := range []argumentCase{
		{
			"recommended-option-set-in-plan-construction", "internal/hitl/plan.go",
			`package hitl
type ApprovalPlan struct{ RecommendedOptionID, Selected string }
func probe(plan *ApprovalPlan) { plan.$ = "allow" }
`, "RecommendedOptionID", "Selected", 3, nil,
		}, {
			"startup-recovery-runs-through-the-registry", "internal/app/start.go",
			`package app
import "github.com/lycaon/lycaon/internal/bootrecovery"
func Recover() {}
func probe() bootrecovery.Entry { $ }
`, "Recover(); return bootrecovery.Entry{}", "return bootrecovery.Entry{Run: func(){ Recover() }}", 4, map[string]string{
				"lycaon/internal/bootrecovery/entry.go": "package bootrecovery\ntype Entry struct{ Run func() }\n",
			},
		},
	} {
		tc.run(t, tc.rule)
	}
	t.Run("codes", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"isolation-codes-have-one-registry", "internal/app/codes.go",
			"package app\nconst code = \"$_UNAVAILABLE\"\n", "SANDBOX", "SERVICE", 2, map[string]string{
				"lycaon/internal/isolation/outcomes.go": "package isolation\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
	t.Run("person", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"acting-fallback-only-for-admitted-authorship", "internal/people/fallback.go",
			`package people
func Acting() {}
func Deciding() {}
func probe() { $() }
`, "Acting", "Deciding", 4, nil,
		}
		tc.checkKey(t, forbiddencalls.Family, "internal/people:probe")
	})
}

func TestProcessBoundarySites(t *testing.T) {
	t.Parallel()
	for _, tc := range []argumentCase{
		{
			"env-truthy-has-one-spelling", "internal/configdir/options.go",
			`package configdir
func EnvTruthy(string) bool { return false }
func probe(v string) bool { return $ }
`, `v == "1" || v == "true"`, "EnvTruthy(v)", 3, nil,
		}, {
			"browser-keeps-its-launcher-process-group", "internal/browser/launch.go",
			`package browser
import "syscall"
func probe(attr *syscall.SysProcAttr) { _ = attr.$ }
`, "Setpgid", "Credential", 3, map[string]string{
				"lycaon/internal/browserengine/engine.go": "package browserengine\n",
			},
		}, {
			"enable-auto-confine-is-production-opt-in", "internal/app/confine_test.go",
			`package app
import "github.com/lycaon/lycaon/internal/confine"
func probe() { confine.$() }
`, "EnableAutoConfine", "Explicit", 3, map[string]string{
				"lycaon/internal/confine/confine.go": "package confine\nfunc EnableAutoConfine() {}\nfunc Explicit() {}\n",
				"lycaon/internal/app/main.go":        "package app\nimport \"github.com/lycaon/lycaon/internal/confine\"\nfunc start() { confine.EnableAutoConfine() }\n",
				"lycaon/config/config.go":            "package config\n",
			},
		},
	} {
		tc.run(t, tc.rule)
	}
	t.Run("dispatch", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"helper-dispatch-is-confine-init", "internal/confine/helper.go",
			`package confine
var IsHelperInvocation, ErrNestedHelper bool
func runHelperIfInvoked() {}
func init() { runHelperIfInvoked() }
func CommandWithLaunchMark() bool { return IsHelperInvocation && $ }
`, "false", "ErrNestedHelper", 5, map[string]string{
				"lycaon/internal/confine/confinetest/run.go": "package confinetest\nimport \"github.com/lycaon/lycaon/internal/confine\"\nfunc Command() { confine.CommandWithLaunchMark() }\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, "CommandWithLaunchMark")
	})
	t.Run("stream", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"engine-serving-path-never-writes-stdout", "internal/startupprotocol/start.go",
			"package startupprotocol\nimport \"os\"\nfunc probe() { _ = os.$ }\n", "Stdout", "Stderr", 3, map[string]string{
				"lycaon/internal/exec/relay_linux.go": "package exec\nfunc runBrokerRelay() {}\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":probe:write")
	})
}

func TestParserBudgetSites(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"TagStrict", "TagIncrementalStrict"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			tc := argumentCase{
				"parses-go-through-the-bounded-seam", "internal/tsparse/tag.go",
				`package tsparse
import tree "github.com/odvcencio/gotreesitter"
func Parse() {}
func probe(t tree.Tagger) { t.$() }
`, method, "TagTree", 4, map[string]string{
					"lycaon/go.mod": invariantstest.FixtureModule + "require github.com/odvcencio/gotreesitter v0.0.0\nreplace github.com/odvcencio/gotreesitter => ../tree\n",
					"tree/go.mod":   "module github.com/odvcencio/gotreesitter\n\ngo 1.26\n",
					"tree/tags.go":  "package tree\ntype Tagger struct{}\nfunc (Tagger) TagTree() {}\nfunc (Tagger) " + method + "() {}\n",
				},
			}
			tc.check(t)
		})
	}
}

func TestHostAndPersistenceSites(t *testing.T) {
	t.Parallel()
	for _, tc := range []argumentCase{
		{
			"device-config-write-door", "internal/app/boot.go",
			`package app
type device interface{ PutModelPolicy(); ReadModelPolicy() }
func probe(d device) { d.$() }
`, "PutModelPolicy", "ReadModelPolicy", 3, map[string]string{
				"lycaon/internal/bootrecovery/run.go": "package bootrecovery\n",
				"lycaon/internal/db/open.go":          "package db\n",
			},
		}, {
			"no-unbounded-http-clients", "internal/httpclient/use.go",
			"package httpclient\nimport \"net/http\"\nfunc probe() { _ = http.Client{$} }\n",
			"", "Timeout: 1", 3, nil,
		}, {
			"provider-http-uses-the-egress-guard", "internal/webresearch/provider.go",
			`package webresearch
import "net/http"
func doProviderHTTP() { validateProviderEndpoint(); providerHTTPThroughDoor() }
func providerHTTPThroughDoor() { ipProviderEgress(); providerHop() }
func validateProviderEndpoint() { ipProviderEgress() }
func ValidateProviderConfigEndpoint() { resolveProviderEgressIPs() }
func resolveProviderEgressIPs() {}
func providerHop() {}
func ipProviderEgress() {}
func probe(c *http.Client) { _ = $ }
`, "http.DefaultClient", "(*http.Client)(c)", 10, map[string]string{
				"lycaon/internal/egress/guard.go": "package egress\nfunc PinnedTransport() {}\n",
			},
		}, {
			"no-unobserved-database-mutations", "internal/db/mutation.go",
			`package db
import ("context"; "database/sql")
func probe(db *sql.DB) error {
 var err error
 _, $ = db.ExecContext(context.Background(), "DELETE FROM notes")
 return err
}
`, "_", "err", 5, nil,
		}, {
			"warm-runner-wired-with-presence-gate", "internal/app/boards/build.go",
			`package boards
import "github.com/lycaon/lycaon/internal/webresearch"
func probe(live func() bool) { _ = webresearch.WarmRunner{$} }
`, "", "Live: live", 3, map[string]string{
				"lycaon/internal/webresearch/warm.go": "package webresearch\ntype WarmRunner struct{ Live func() bool }\n",
			},
		},
	} {
		tc.run(t, tc.rule)
	}
	for _, tc := range []argumentCase{
		{
			"dirty-tree-reaches-commits-only-through-authorship", "internal/tools/native/commit.go",
			`package native
import "github.com/lycaon/lycaon/internal/git"
func probe(m git.GitManager) { m.$() }
`, "ChangedPaths", "CommittedPaths", 3, map[string]string{
				"lycaon/internal/git/paths.go":                       "package git\ntype GitManager struct{}\nfunc (GitManager) ChangedPaths() {}\nfunc (GitManager) CommittedPaths() {}\n",
				"lycaon/internal/tools/native/git_commit_staging.go": "package native\n",
			},
		}, {
			"argv-has-one-whitespace-vocabulary", "internal/argv/parse.go",
			"package argv\nimport \"strings\"\nfunc probe(s string) { _ = strings.$(s) }\n",
			"TrimSpace", "Clone", 3, map[string]string{"lycaon/internal/argv/whitespace.go": "package argv\n"},
		},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			tc.checkKey(t, forbiddencalls.Family, tc.file)
		})
	}
}
