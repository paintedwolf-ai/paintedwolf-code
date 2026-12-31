package output

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSARIFParserRejectsMissingRunsAndAcceptsEmptyRuns(t *testing.T) {
	p := newSARIFParser()
	for name, raw := range map[string]string{
		"null":        `null`,
		"empty_obj":   `{}`,
		"null_runs":   `{"runs":null}`,
		"no_runs_key": `{"version":"2.1.0"}`,
	} {
		t.Run(name, func(t *testing.T) {
			res, err := p.Parse([]byte(raw))
			if err == nil {
				t.Fatalf("Parse(%s) = %+v, want error for missing runs", raw, res)
			}
		})
	}

	res, err := p.Parse([]byte(`{"version":"2.1.0","runs":[]}`))
	testutil.FailErr(t, "Parse empty runs", err)
	if res == nil || res.FindingsCount != 0 || len(res.Findings) != 0 {
		t.Fatalf("Parse(empty runs) = %+v, want 0 findings", res)
	}
}
