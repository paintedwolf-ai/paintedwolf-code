package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

const checkpointFixture = "lycaon/internal/hitl/checkpoint.go"

type approvalFailureModes struct {
	rule            invariants.Invariant
	clean           map[string]string
	seeded          map[string]string
	renamed         map[string]string
	empty           map[string]string
	unreadableFiles map[string]string
}

func (m approvalFailureModes) run(t *testing.T) {
	t.Helper()
	for name, tc := range map[string]struct {
		files     map[string]string
		want      invariantstest.Outcome
		wantCount int
	}{
		"clean":      {files: m.clean, want: invariantstest.Passes},
		"seeded":     {files: m.seeded, want: invariantstest.Violates, wantCount: 1},
		"renamed":    {files: m.renamed, want: invariantstest.MissesAnchor},
		"empty":      {files: m.empty, want: invariantstest.Fails},
		"unreadable": {files: m.unreadableFiles, want: invariantstest.Fails},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), m.rule)
			invariantstest.Expect(t, result, tc.want, tc.wantCount)
		})
	}
}

func checkpointSource(wait string) string {
	return "package hitl\n\ntype Cards struct{}\n\nfunc (Cards) RequestCheckpoint() string { return \"\" }\n\nfunc " + wait + "(id string) bool { return id != \"\" }\n"
}

func TestApprovalCardAnswersFailClosed(t *testing.T) {
	t.Parallel()
	const caller = "lycaon/internal/review/review.go"
	header := "package review\n\nimport \"github.com/lycaon/lycaon/internal/hitl\"\n\nfunc open(c hitl.Cards) string { return c.RequestCheckpoint() }\n\n"
	clean := map[string]string{
		checkpointFixture: checkpointSource("WaitForCheckpoint"),
		caller:            header + "func Review(c hitl.Cards) bool { return hitl.WaitForCheckpoint(open(c)) }\n",
	}
	rule := invariantstest.Bare(invariantstest.Rule(t, failclosed.Family, "approval-cards-deliver-their-answer"))
	approvalFailureModes{
		rule:  rule,
		clean: clean,
		// Reaching another card's wait through a second function covers nothing here.
		seeded: invariantstest.With(clean, map[string]string{
			caller: "package review\n\nimport \"github.com/lycaon/lycaon/internal/hitl\"\n\n" +
				"func Review(c hitl.Cards) { _ = c.RequestCheckpoint(); authorize() }\n\n" +
				"func authorize() bool { return other(\"\") }\n\nfunc other(id string) bool { return hitl.WaitForCheckpoint(id) }\n",
		}),
		renamed:         invariantstest.With(clean, map[string]string{checkpointFixture: checkpointSource("Await"), caller: header}),
		empty:           map[string]string{checkpointFixture: checkpointSource("WaitForCheckpoint")},
		unreadableFiles: invariantstest.With(clean, map[string]string{"lycaon/internal/review/broken.go": "package review\n\nfunc broken( {\n"}),
	}.run(t)
}

func TestCheckpointRegistrationsEndFromStoredState(t *testing.T) {
	t.Parallel()
	const (
		gateFixture = "lycaon/internal/session/approvalstate/gate.go"
		caller      = "lycaon/internal/session/broker.go"
	)
	gateSource := func(method string) string {
		return "package approvalstate\n\ntype AskGate interface { " + method + "(string, string, string) }\n"
	}
	hitlSource := "package hitl\n\ntype Cards struct{}\n\nfunc (Cards) PollCheckpoint(id string) bool { return id != \"\" }\n"
	clean := map[string]string{
		checkpointFixture: hitlSource,
		gateFixture:       gateSource("FinishCheckpoint"),
		caller: "package session\n\nimport (\n\t\"github.com/lycaon/lycaon/internal/hitl\"\n\t\"github.com/lycaon/lycaon/internal/session/approvalstate\"\n)\n\n" +
			"func ended(c hitl.Cards, id string) bool { return c.PollCheckpoint(id) }\n\n" +
			"func Begin(g approvalstate.AskGate, c hitl.Cards, id string) {\n\tif ended(c, id) { g.FinishCheckpoint(\"s\", \"k\", id) }\n}\n",
	}
	rule := invariantstest.Bare(invariantstest.Rule(t, failclosed.Family, "checkpoint-registrations-end-from-stored-state"))
	approvalFailureModes{
		rule:  rule,
		clean: clean,
		seeded: invariantstest.With(clean, map[string]string{
			caller: "package session\n\nimport (\n\t\"github.com/lycaon/lycaon/internal/hitl\"\n\t\"github.com/lycaon/lycaon/internal/session/approvalstate\"\n)\n\n" +
				"func Settle(g approvalstate.AskGate, _ hitl.Cards, id string) {\n\tg.FinishCheckpoint(\"s\", \"k\", id)\n}\n",
		}),
		renamed:         invariantstest.With(clean, map[string]string{gateFixture: gateSource("ClearCheckpoint"), caller: "package session\n"}),
		empty:           map[string]string{checkpointFixture: hitlSource, gateFixture: gateSource("FinishCheckpoint")},
		unreadableFiles: invariantstest.With(clean, map[string]string{"lycaon/internal/session/broken.go": "package session\n\nfunc broken( {\n"}),
	}.run(t)
}

func TestCredentialPlacesHaveOneList(t *testing.T) {
	t.Parallel()
	const (
		catalog  = "lycaon/config/packs/painted-wolf/security/host/credential-files.yaml"
		reader   = "lycaon/internal/protectedpath/credential_files.go"
		executor = "lycaon/internal/runner/run.go"
	)
	source := func(name string) string {
		return "package protectedpath\n\nfunc " + name + "(path string) bool { return path != \"\" }\n"
	}
	list := func(places string) string {
		return "package runner\n\nvar closed = []string{" + places + "}\n"
	}
	clean := map[string]string{
		catalog: "files:\n  - \"**/.env\"\n  - \"**/.ssh/*\"\n  - \"**/.aws/**\"\nfolders:\n  - \"**/.gnupg\"\n",
		reader:  source("IsCredentialFile"),
		// One folder, and files in it, are a program's own business.
		executor: list(`".ssh", ".ssh/known_hosts", ".env"`),
	}
	rule := invariantstest.Bare(invariantstest.Rule(t, failclosed.Family, "credential-places-have-one-list"))
	approvalFailureModes{
		rule:            rule,
		clean:           clean,
		seeded:          invariantstest.With(clean, map[string]string{executor: list(`".git/hooks", ".ssh", ".gnupg", ".aws"`)}),
		renamed:         invariantstest.With(clean, map[string]string{reader: source("Holds")}),
		empty:           invariantstest.With(clean, map[string]string{catalog: "files:\n  - \"**/.env\"\nfolders: []\n"}),
		unreadableFiles: invariantstest.With(clean, map[string]string{"lycaon/internal/runner/broken.go": "package runner\n\nfunc broken( {\n"}),
	}.run(t)
}

func TestRefusalRecoveryRequestsFailClosed(t *testing.T) {
	t.Parallel()
	const (
		recoveries = "lycaon/internal/confine/refusal.go"
		policies   = "lycaon/config/packs/painted-wolf/security/policy/"
	)
	source := func(typeName string) string {
		return "package confine\n\ntype " + typeName + " string\n\nconst RecoverWriteRoot " + typeName + " = \"write_root\"\n"
	}
	clean := map[string]string{
		recoveries:                               source("RefusalRecovery"),
		policies + "SANDBOX_TRY_WRITE_ROOT.yaml": "fix: Submit it with `capability_request.write_root`.\n",
	}
	rule := invariantstest.Bare(invariantstest.Rule(t, enumclosure.Family, "refusal-recoveries-name-their-request"))
	approvalFailureModes{
		rule:            rule,
		clean:           clean,
		seeded:          invariantstest.With(clean, map[string]string{recoveries: source("RefusalRecovery") + "\nconst RecoverCamera RefusalRecovery = \"camera\"\n"}),
		renamed:         invariantstest.With(clean, map[string]string{recoveries: source("Recovery")}),
		empty:           map[string]string{recoveries: source("RefusalRecovery"), policies + "OTHER.yaml": "fix: ''\n"},
		unreadableFiles: invariantstest.With(clean, map[string]string{"lycaon/internal/confine/broken.go": "package confine\n\nfunc broken( {\n"}),
	}.run(t)
}
