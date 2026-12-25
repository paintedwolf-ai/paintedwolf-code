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

type Wire struct {
	Items []string ` + "`json:\"items\"`" + `
}

func (w Wire) MarshalJSON() ([]byte, error) { return json.Marshal(w.Items) }

type Decoder struct {
	Code int
}

func (d *Decoder) UnmarshalJSON(data []byte) error { return json.Unmarshal(data, &d.Code) }

type Plain struct {
	Name string ` + "`json:\"name\"`" + `
}

type Extended struct {
	Wire
	FollowUp string ` + "`json:\"follow_up\"`" + `
}

type Pointer struct {
	*Wire
	Extra bool ` + "`json:\"extra\"`" + `
}

type Sibling struct {
	Wire
	Plain
}

type Unmarshaled struct {
	Decoder
	Extra string ` + "`json:\"extra\"`" + `
}

type Untagged struct {
	Wire
	Extra bool
}

func writeAny(v any) ([]byte, error) { return json.Marshal(v) }

func encodeUntagged(u Untagged) ([]byte, error) { return json.Marshal(u) }

func use() ([]byte, error) {
	_, _ = encodeUntagged(Untagged{})
	return writeAny([]any{
		Extended{}, Pointer{}, Sibling{}, Unmarshaled{},
		struct {
			Wire
			Extra bool ` + "`json:\"extra\"`" + `
		}{},
	})
}
`,
	}
	passing := map[string]string{
		"lycaon/internal/fixture/example.go": `package fixture

import "encoding/json"

type Wire struct {
	Items []string ` + "`json:\"items\"`" + `
}

func (w Wire) MarshalJSON() ([]byte, error) { return json.Marshal(w.Items) }

type Plain struct {
	Name string ` + "`json:\"name\"`" + `
}

type NamedField struct {
	Wire     Wire   ` + "`json:\"wire\"`" + `
	FollowUp string ` + "`json:\"follow_up\"`" + `
}

// A struct that declares its own MarshalJSON decides its encoding.
type Decided struct {
	Wire
	Extra bool ` + "`json:\"extra\"`" + `
}

func (d Decided) MarshalJSON() ([]byte, error) { return json.Marshal(d.Extra) }

// Without exported JSON fields of its own, the struct has nothing to lose.
type Composed struct {
	Wire
	count int
}

type Promoted struct {
	Plain
	Extra bool ` + "`json:\"extra\"`" + `
}

func writeAny(v any) ([]byte, error) { return json.Marshal(v) }

func use() ([]byte, error) {
	var p Promoted
	_ = json.Unmarshal(nil, &p)
	return writeAny([]any{NamedField{}, Decided{}, Composed{count: 1}, p})
}
`,
	}

	res := invariants.Evaluate(invariantstest.Fixture(t, failing), check)
	invariantstest.Expect(t, res, invariantstest.Violates, 6)
	invariantstest.ExpectSite(t, res.Violations, "internal/fixture/example.go", 21, "Extended")
	invariantstest.ExpectSite(t, res.Violations, "internal/fixture/example.go", 26, "Pointer")
	invariantstest.ExpectSite(t, res.Violations, "internal/fixture/example.go", 31, "Sibling")
	invariantstest.ExpectSite(t, res.Violations, "internal/fixture/example.go", 36, "Unmarshaled")
	invariantstest.ExpectSite(t, res.Violations, "internal/fixture/example.go", 48, "Untagged")
	invariantstest.ExpectSite(t, res.Violations, "internal/fixture/example.go", 54, "MarshalJSON")
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, passing), check), invariantstest.Passes, 0)
}
