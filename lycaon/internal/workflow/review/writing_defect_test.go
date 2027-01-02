package review

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

// The claims verdict that stalled a security survey never closed its coverage,
// so every later member was read inside it. The refusal says where to close it.
func TestAWritingDefectNamesWhereTheVerdictBreaks(t *testing.T) {
	manifests, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load workflows", err)
	survey, err := manifests.Get("security-survey", "2.0.1")
	testutil.FailErr(t, "read survey", err)
	phase, ok := survey.PhaseByID("claims")
	if !ok || phase.ReviewLoop == nil {
		t.Fatal("the survey has no claims review")
	}
	schema := verdictSchema(*phase.ReviewLoop, survey.ReportBrief())
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "review_loop", "survey_claims_unclosed_coverage.json"))
	testutil.FailErr(t, "read observed verdict", err)
	var observed map[string]any
	testutil.FailErr(t, "decode observed verdict", json.Unmarshal(raw, &observed))

	refused := errors.New("refused")
	for _, tc := range []struct {
		name       string
		submission map[string]any
		names      []string
	}{
		{"unclosed coverage", observed, []string{"verdict.coverage", "set_asides", "threat_model"}},
		{"members inside coverage", map[string]any{"verdict": map[string]any{
			"verdict": "CLAIMED", "claims": []any{}, "coverage": map[string]any{"revision": "r", "assessments": []any{}, "set_asides": []any{}},
		}}, []string{"verdict.coverage", "set_asides"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := writingDefect(schema, tc.submission, refused)
			for _, name := range tc.names {
				if !strings.Contains(got.Error(), name) {
					t.Fatalf("reason %q lacks %s", got, name)
				}
			}
		})
	}
	well := map[string]any{"verdict": map[string]any{"verdict": "CLAIMED", "claims": []any{}}}
	if got := writingDefect(schema, well, refused); !errors.Is(got, refused) {
		t.Fatalf("a well written verdict has the defect %v", got)
	}
}
