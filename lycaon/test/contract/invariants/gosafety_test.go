package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/gosafety"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestReturnedFunctionNeverCallsItsResult(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, gosafety.Family, "returned-function-never-calls-its-result")

	failing := map[string]string{
		"lycaon/internal/fixture/example.go": `package fixture

func open(base func()) (release func(), err error) {
	release = base
	finish := func() {
		release()
	}
	return finish, nil
}
`,
	}
	passing := map[string]string{
		"lycaon/internal/fixture/example.go": `package fixture

func open(base func()) (release func(), err error) {
	prev := base
	finish := func() {
		prev()
	}
	return finish, nil
}
`,
	}

	res := invariants.Evaluate(invariantstest.Fixture(t, failing), check)
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "internal/fixture/example.go", 8, "")
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, passing), check), invariantstest.Passes, 0)
}

func TestEmbeddedJSONMarshalerNeverHidesStructFields(t *testing.T) {
	t.Parallel()
	check := invariantstest.Rule(t, gosafety.Family, "embedded-json-marshaler-never-hides-struct-fields")

	failing := map[string]string{
		"lycaon/internal/fixture/example.go": `package fixture

import "encoding/json"

type Result struct{ Code int }

func (r Result) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.Code)
}

type Saved struct {
	Result
	FollowUp string ` + "`json:\"follow_up\"`" + `
}

func writeAny(v any) ([]byte, error) {
	return json.Marshal(v)
}

func encode(s Saved) ([]byte, error) {
	return writeAny(s)
}
`,
	}
	passing := map[string]string{
		"lycaon/internal/fixture/example.go": `package fixture

import "encoding/json"

type Result struct{ Code int }

func (r Result) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.Code)
}

type Saved struct {
	Result   Result ` + "`json:\"result\"`" + `
	FollowUp string ` + "`json:\"follow_up\"`" + `
}

func writeAny(v any) ([]byte, error) {
	return json.Marshal(v)
}

func encode(s Saved) ([]byte, error) {
	return writeAny(s)
}
`,
	}

	res := invariants.Evaluate(invariantstest.Fixture(t, failing), check)
	invariantstest.Expect(t, res, invariantstest.Violates, 1)
	invariantstest.ExpectSite(t, res.Violations, "internal/fixture/example.go", 11, "")
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, passing), check), invariantstest.Passes, 0)
}
