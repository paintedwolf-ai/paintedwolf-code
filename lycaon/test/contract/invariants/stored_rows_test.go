package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestStoredRowReadersKeepDecodeErrors(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Bare(invariantstest.Rule(t, failclosed.Family, "stored-row-readers-keep-decode-errors"))
	const path = "internal/scan/row.go"
	for name, tc := range map[string]struct {
		body   string
		want   invariantstest.Outcome
		column int
	}{
		"returned":        {"at, err := db.ParseTime(r.At); return at, err", invariantstest.Passes, 0},
		"dropped":         {"at, _ := db.ParseTime(r.At); return at, nil", invariantstest.Violates, 10},
		"only on success": {"if at, err := db.ParseTime(r.At); err == nil { return at, nil }; return \"\", nil", invariantstest.Violates, 15},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/db/db.go": `package db
type Row struct{ At string }
func UnmarshalJSON(string, any) error { return nil }
func ParseTime(at string) (string, error) { return at, nil }
func TimePtrFromNull(at string) (*string, error) { return &at, nil }
`,
				"lycaon/" + path: "package scan\nimport \"github.com/lycaon/lycaon/internal/db\"\nfunc read(r db.Row) (string, error) {\n" + tc.body + "\n}\n",
			}), rule)
			invariantstest.Expect(t, result, tc.want, 1)
			if tc.want == invariantstest.Violates {
				invariantstest.ExpectSite(t, result.Violations, "lycaon/"+path, 4, tc.column, invariants.ID{Call: "check", Finding: "violation", Key: path + ":read"})
			}
		})
	}
}
