package invariants_test

import (
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
)

const fixtureSpec = `openapi: 3.1.0
paths:
  /v1/widgets:
    get:
      operationId: listWidgets
      responses:
        "200":
          description: ok
components:
  schemas:
    Widget:
      type: object
`

var specTree = map[string]string{"docs/openapi.yaml": fixtureSpec}

func TestRoutesHaveOperationIDs(t *testing.T) {
	t.Parallel()
	operationIDs := invariantstest.Rule(t, specsync.Family, "routes-have-operation-ids")
	for name, tc := range map[string]struct {
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
	}{
		"clean": {rule: operationIDs, files: specTree, want: invariantstest.Passes},
		"seeded violation": {rule: operationIDs, files: map[string]string{
			"docs/openapi.yaml": `openapi: 3.1.0
paths:
  /v1/widgets:
    get:
      responses: {}
components:
  schemas:
    Widget: {type: object}
`,
		}, want: invariantstest.Violates},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule), tc.want, 1)
		})
	}
}

// A document that invariantstest.Fails to load invariantstest.Fails every rule that reads it, not only
// the first.
func TestFailedLoadFailsEveryReader(t *testing.T) {
	t.Parallel()
	corpus := invariantstest.Fixture(t, map[string]string{"docs/openapi.yaml": "paths: [unclosed\n"})
	for _, name := range []string{"routes-have-operation-ids", "route-security", "openapi-operation-ids"} {
		invariantstest.Expect(t, invariants.Evaluate(corpus, invariantstest.Rule(t, specsync.Family, name)), invariantstest.Fails, 0)
	}
}

func TestWorkerStateReasonsMatchBothWays(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, specsync.Family, "worker-state-reasons-match-the-wire")
	files := map[string]string{
		"lycaon/internal/workerstate/state.go": `package workerstate
type Reason string
const ReasonNone Reason = ""
const Waiting Reason = "waiting"
`,
		"lycaon/pkg/api/state.go": `package api
type WorkerStateReason string
const Waiting WorkerStateReason = "waiting"
`,
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)
	files["lycaon/internal/workerstate/state.go"] += `const Lost Reason = "lost"`
	files["lycaon/pkg/api/state.go"] += `const Closed WorkerStateReason = "closed"`
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Violates, 2)
}
