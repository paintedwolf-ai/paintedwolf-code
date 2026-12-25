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
