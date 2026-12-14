package providerboundary_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"github.com/lycaon/lycaon/test/contract/invariants/providerboundary"
)

func TestModelAndProviderIdentityPackageBoundary(t *testing.T) {
	rule := invariantstest.Bare(invariantstest.Rule(t, providerboundary.Family, "model-and-provider-identity-stays-in-adapters"))

	base := map[string]string{
		"lycaon/internal/llm/llm.go": `package llm

type Request struct {
	ModelID string
}
`,
		"lycaon/internal/llm/providers/adapter.go": `package providers

import (
	"strings"

	"github.com/lycaon/lycaon/internal/llm"
)

func Normalize(req llm.Request) string {
	if strings.HasPrefix(req.ModelID, "accounts/") {
		return strings.TrimPrefix(req.ModelID, "accounts/")
	}
	return req.ModelID
}
`,
		"lycaon/internal/llm/providerkind/model_id_namespace.go": `package providerkind

import (
	"strings"

	"github.com/lycaon/lycaon/internal/llm"
)

func StripModelID(req llm.Request) string {
	if strings.HasPrefix(req.ModelID, "accounts/") {
		return strings.TrimPrefix(req.ModelID, "accounts/")
	}
	if strings.HasPrefix(req.ModelID, "@cf/") || strings.HasPrefix(req.ModelID, "@hf/") {
		return req.ModelID
	}
	return req.ModelID
}
`,
	}

	t.Run("permits_providers_and_providerkind", func(t *testing.T) {
		corpus := invariantstest.Fixture(t, base)
		res := invariants.Evaluate(corpus, rule)
		invariantstest.Expect(t, res, invariantstest.Passes, 0)
	})

	t.Run("rejects_modelinfo", func(t *testing.T) {
		files := invariantstest.With(base, map[string]string{
			"lycaon/internal/llm/modelinfo/info.go": `package modelinfo

import (
	"strings"

	"github.com/lycaon/lycaon/internal/llm"
)

func Strip(req llm.Request) bool {
	return strings.HasPrefix(req.ModelID, "@cf/")
}
`,
		})
		corpus := invariantstest.Fixture(t, files)
		res := invariants.Evaluate(corpus, rule)
		invariantstest.Expect(t, res, invariantstest.Violates, 1)
		if !strings.Contains(res.Violations[0], "internal/llm/modelinfo/info.go") {
			t.Fatalf("expected violation in internal/llm/modelinfo/info.go, got: %s", res.Violations[0])
		}
	})
}
