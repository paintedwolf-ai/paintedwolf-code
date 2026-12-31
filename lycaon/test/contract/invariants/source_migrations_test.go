package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestRenderImportRule(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, forbiddencalls.Family, "render-path-files-avoid-io-imports")
	const helper = "lycaon/internal/guidance/helper_linux.go"
	files := map[string]string{
		"lycaon/internal/guidance/renderer.go": `package guidance
type StaticRejectFormatter struct{}
func (f StaticRejectFormatter) Format() { f.helper() }
func (f StaticRejectFormatter) helper() { local[int](0) }
func EnvelopeHintMessage() {}
`,
		helper: "package guidance; func local[T any](T) {}",
		"lycaon/internal/guidance/subpackage/helper.go": "package subpackage; import _ \"net\"; func local() {}",
		"lycaon/internal/parse/validate.go":             "package parse; type DefaultService struct{}; func (DefaultService) Validate() {}",
		"lycaon/internal/hostcmd/validate.go":           "package hostcmd; type Runner struct{}; func (Runner) ValidateStages() {}",
		"lycaon/internal/scan/output/parse.go":          "package output; func ParseOutput() {}",
		"lycaon/internal/session/guidancedelivery/emit.go": `package guidancedelivery
type Service struct{}
func (Service) Emit() {}
func (Service) EmitEager() {}
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), invariantstest.Passes, 0)
	result := invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		helper: `package guidance; import _ "net/http"; func local[T any](T) {}`,
	})), check)
	invariantstest.Expect(t, result, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/guidance/helper_linux.go", 1, 26, invariants.ID{Call: "check", Finding: "violation", Key: "internal/guidance/helper_linux.go"})
}

func TestDiscoveryEnumFindsInferredConstants(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, enumclosure.Family, "provider-discovery-strategies-have-rationale")
	rel := "lycaon/internal/llm/providerprofile/profile.go"
	const registry = "lycaon/test/contract/invariants/enumclosure/discovery.go"
	files := map[string]string{
		registry: `package enumclosure
var discoveryKeepSet = map[string]string{
	"configured": "listed",
	"none": "no listing",
}
`,
		rel: `package providerprofile
type DiscoveryStrategy string
const Configured DiscoveryStrategy = "configured"
const Undocumented = DiscoveryStrategy("future")
const Duplicate = Configured
`,
	}
	result := invariants.Evaluate(invariantstest.Fixture(t, files), check)
	invariantstest.Expect(t, result, invariantstest.Violates, 3)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+strings.TrimPrefix(rel, "lycaon/"), 4, 7, invariants.ID{Call: "agree_1", Finding: "only_in_declared", Key: "future"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+strings.TrimPrefix(rel, "lycaon/"), 5, 7, invariants.ID{Call: "check", Finding: "violation", Key: "Duplicate"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+strings.TrimPrefix(registry, "lycaon/"), 4, 2, invariants.ID{Call: "agree_1", Finding: "only_in_registered", Key: "none"})
	files[rel] = strings.Replace(files[rel], "const Undocumented = DiscoveryStrategy(\"future\")\nconst Duplicate = Configured", "const None = DiscoveryStrategy(\"none\")", 1)
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), invariantstest.Passes, 0)
}

func TestDiscoveryDispatchExhaustiveness(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, enumclosure.Family, "provider-discovery-strategies-are-dispatched")
	const profileGo = `package providerprofile
type DiscoveryStrategy string
const (
	DiscoveryConfigured DiscoveryStrategy = "configured"
	DiscoveryAnthropic  DiscoveryStrategy = "anthropic"
	DiscoveryNone       DiscoveryStrategy = "none"
)
type Profile struct { Discovery DiscoveryStrategy }
`
	eval := func(llmGo string) invariants.Result {
		return invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
			"lycaon/internal/llm/providerprofile/profile.go": profileGo,
			"lycaon/internal/llm/registry_discovery.go":      llmGo,
		}), check)
	}

	clean := `package llm
import "github.com/lycaon/lycaon/internal/llm/providerprofile"
func fetchDiscoveredModels(p providerprofile.Profile) {
	switch p.Discovery {
	case providerprofile.DiscoveryNone:
	case providerprofile.DiscoveryAnthropic:
	case providerprofile.DiscoveryConfigured:
	default:
	}
}
`
	invariantstest.Expect(t, eval(clean), invariantstest.Passes, 0)

	missingArm := `package llm
import "github.com/lycaon/lycaon/internal/llm/providerprofile"
func fetchDiscoveredModels(p providerprofile.Profile) {
	switch p.Discovery {
	case providerprofile.DiscoveryNone:
	case providerprofile.DiscoveryConfigured:
	default:
	}
}
`
	res := eval(missingArm)
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/llm/providerprofile/profile.go", 5, 2, invariants.ID{Call: "agree_2", Finding: "only_in_declared", Key: "anthropic"})

	hiddenInClosure := `package llm
import "github.com/lycaon/lycaon/internal/llm/providerprofile"
func fetchDiscoveredModels(p providerprofile.Profile) {
	_ = func() {
		switch p.Discovery {
		case providerprofile.DiscoveryAnthropic:
		}
	}
	switch p.Discovery {
	case providerprofile.DiscoveryNone:
	case providerprofile.DiscoveryConfigured:
	default:
	}
}
`
	res = eval(hiddenInClosure)
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/llm/providerprofile/profile.go", 5, 2, invariants.ID{Call: "agree_2", Finding: "only_in_declared", Key: "anthropic"})

	duplicateSwitch := `package llm
import "github.com/lycaon/lycaon/internal/llm/providerprofile"
func fetchDiscoveredModels(p providerprofile.Profile) {
	switch p.Discovery {
	case providerprofile.DiscoveryNone:
	case providerprofile.DiscoveryConfigured:
	}
	switch p.Discovery {
	case providerprofile.DiscoveryAnthropic:
	}
}
`
	res = eval(duplicateSwitch)
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/llm/registry_discovery.go", 3, 1, invariants.ID{Call: "check", Finding: "violation", Key: "fetchDiscoveredModels-switch-count"})
}

func TestSourceFeedDoorRule(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, enumclosure.Family, "source-feed-doors-have-emit-sites")
	const (
		sourcefeed = "lycaon/internal/sourcefeed/doors.go"
		editor     = "lycaon/internal/editordoc/commit.go"
		importFeed = "\nimport feed \"github.com/lycaon/lycaon/internal/sourcefeed\"\n"
	)
	files := map[string]string{
		sourcefeed: `package sourcefeed
type EmitDoor string
const (
	Agent EmitDoor = "agent.mutation"
	Editor EmitDoor = "editor.save"
	Promotion EmitDoor = "worker.promotion"
	Put EmitDoor = "user.put"
	Post EmitDoor = "user.post"
	Rename EmitDoor = "lifecycle.rename"
	Delete EmitDoor = "lifecycle.delete"
	Copy EmitDoor = "lifecycle.copy"
	Replace EmitDoor = "search.replace_apply"
)
func Emit() {}
func EmitTx() {}
func EmitBatch() {}
func EmitBatchTx() {}
`,
		editor: "package editordoc" + importFeed + "type saveCommitter struct{}; func (saveCommitter) commit() { feed.EmitTx() }",
		"lycaon/internal/projectsource/commit.go": "package projectsource" + importFeed + `
type sourceSettlement struct{}
func commitSourceMutationTxWithCache() { feed.EmitBatchTx() }
func (s *sourceSettlement) commitPreparedRows() { feed.EmitBatchTx() }
func (s *sourceSettlement) commitWithoutStore() { feed.EmitBatch() }
`,
		"lycaon/internal/tools/native/record.go": "package native" + importFeed + `
func commitAgentMutationTx() { feed.EmitTx() }
func commitAgentMutationWithoutStore() { feed.Emit() }
`,
		"lycaon/internal/worker/promotion.go": "package worker" + importFeed + "type SQLStore struct{}; func (*SQLStore) CommitPromotion() { feed.EmitBatchTx() }",
	}
	result := invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		editor: strings.Replace(files[editor], "feed.EmitTx()", "_ = feed.EmitTx", 1),
	})), check)
	invariantstest.Expect(t, result, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/internal/editordoc/commit.go", 3, 30, invariants.ID{Call: "check", Finding: "violation", Key: "internal/editordoc/commit.go:saveCommitter.commit"})
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), check), invariantstest.Passes, 0)
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		editor: strings.Replace(files[editor], "feed.EmitTx()", "_ = feed.EmitTx; feed := struct{ EmitTx func() }{}; feed.EmitTx()", 1),
	})), check), invariantstest.Violates, 1)
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, invariantstest.With(files, map[string]string{
		sourcefeed: files[sourcefeed] + "\nconst Unregistered = EmitDoor(\"unnamed\")\n",
	})), check), invariantstest.Violates, 2)
}
