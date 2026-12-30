package evidence_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
)

func TestRecallExcerptsUseProviderProjection(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		visible       []string
		hidden        string
	}{
		{"search", `{"hits":[{"hit_id":"hidden-hit-identity","path":"fixture.go","snippet":"visible search snippet","body":["recall says \"hello\" today"]}]}`, []string{`recall says "hello" today`, "visible search snippet"}, "hidden-hit-identity"},
		{"history", `{"history":{"format":"record","recorded":true,"entries":[{"content":"recalled \"record\" text"}]}}`, []string{`recalled "record" text`}, "body_part"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: t.TempDir()}, "recall", nil, evidence.ToolOutput{Body: tc.payload})
			for _, quote := range tc.visible {
				if ok, _ := evidence.VerifyRecord(rec, evidence.Claim{Excerpt: quote}); !ok {
					t.Errorf("rejected visible excerpt %q", quote)
				}
			}
			if ok, _ := evidence.VerifyRecord(rec, evidence.Claim{Excerpt: tc.hidden}); ok {
				t.Errorf("grounded a non-source token %q", tc.hidden)
			}
		})
	}
}

func TestSourceHistoryExcerptsUseProviderLines(t *testing.T) {
	const payload = `{"mode":"version","path":"fixture.go","content":"    14: version says \"hello\" today","offset":14,"end_line":14,"receipt":{"tool":"source_history"}}`
	rec := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: t.TempDir()}, "source_history", nil, evidence.ToolOutput{Body: payload})
	const quote = `version says "hello" today`
	for _, claim := range []evidence.Claim{{Excerpt: quote}, {Path: "fixture.go", Line: 14, Excerpt: quote}} {
		if ok, _ := evidence.VerifyRecord(rec, claim); !ok {
			t.Errorf("rejected a delivered excerpt: %+v", claim)
		}
	}
	for _, claim := range []evidence.Claim{
		{Excerpt: `"content":`},
		{Path: "fixture.go", Line: 25, Excerpt: quote},
		{Path: "other.go", Line: 14, Excerpt: quote},
	} {
		if ok, _ := evidence.VerifyRecord(rec, claim); ok {
			t.Errorf("accepted an unsupported excerpt claim: %+v", claim)
		}
	}
}
