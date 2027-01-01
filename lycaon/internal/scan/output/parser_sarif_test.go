package output

import "testing"

func TestSARIFParserRejectsReportsWithoutARun(t *testing.T) {
	p := newSARIFParser()
	for name, raw := range map[string]string{
		"null":        `null`,
		"empty_obj":   `{}`,
		"null_runs":   `{"runs":null}`,
		"no_runs_key": `{"version":"2.1.0"}`,
		"empty_runs":  `{"version":"2.1.0","runs":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			res, err := p.Parse([]byte(raw))
			if err == nil {
				t.Fatalf("Parse(%s) = %+v, want error for missing runs", raw, res)
			}
		})
	}
}
