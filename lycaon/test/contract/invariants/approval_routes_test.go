package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

const checkpointFixture = "lycaon/internal/hitl/checkpoint.go"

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
	failureModes{
		rule:  rule,
		clean: clean,
		// Reaching another card's wait through a second function covers nothing here.
		seeded: invariantstest.With(clean, map[string]string{
			caller: "package review\n\nimport \"github.com/lycaon/lycaon/internal/hitl\"\n\n" +
				"func Review(c hitl.Cards) { _ = c.RequestCheckpoint(); authorize() }\n\n" +
				"func authorize() bool { return other(\"\") }\n\nfunc other(id string) bool { return hitl.WaitForCheckpoint(id) }\n",
		}),
		renamed:         invariantstest.With(clean, map[string]string{checkpointFixture: checkpointSource("Await"), caller: header}),
		empty:           tree(map[string]string{checkpointFixture: checkpointSource("WaitForCheckpoint")}),
		unreadable:      rule,
		unreadableFiles: invariantstest.With(clean, map[string]string{"lycaon/internal/review/broken.go": "package review\n\nfunc broken( {\n"}),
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
	failureModes{
		rule:            rule,
		clean:           clean,
		seeded:          invariantstest.With(clean, map[string]string{recoveries: source("RefusalRecovery") + "\nconst RecoverCamera RefusalRecovery = \"camera\"\n"}),
		renamed:         invariantstest.With(clean, map[string]string{recoveries: source("Recovery")}),
		empty:           tree(map[string]string{recoveries: source("RefusalRecovery"), policies + "OTHER.yaml": "fix: ''\n"}),
		unreadable:      rule,
		unreadableFiles: invariantstest.With(clean, map[string]string{"lycaon/internal/confine/broken.go": "package confine\n\nfunc broken( {\n"}),
	}.run(t)
}
