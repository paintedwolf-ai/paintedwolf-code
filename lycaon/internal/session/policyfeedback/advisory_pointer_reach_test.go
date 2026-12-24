package policyfeedback

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/toolreach"
)

type pointerPair struct{ long, short string }

func pointerReaches() map[string]toolreach.Request {
	queryField := map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}
	otherField := map[string]any{"type": "object", "properties": map[string]any{"widen": map[string]any{"type": "string"}}}
	reaches := map[string]toolreach.Request{}
	for _, offered := range [][]string{nil, {"read"}, {"python"}, {"recall"}, {"read", "recall"}, {"command"}, {"command", "recall"}} {
		for _, cat := range []bool{false, true} {
			for schemaName, schema := range map[string]map[string]any{"none": nil, "other": otherField, "query": queryField} {
				req := toolreach.Offered(offered).WithPrograms(func(name string) bool { return cat && name == "cat" })
				if schema != nil {
					req = req.WithSchemas(map[string]map[string]any{"recall": schema})
				}
				reaches[fmt.Sprintf("%v cat=%v recall=%s", offered, cat, schemaName)] = req
			}
		}
	}
	return reaches
}

// Over every reader reach and retention outcome, a pointer names only a
// location the reader can open, names the recall handle beside the file only
// when one recall read returns the whole detail, and changes with the
// completeness of the location it names.
func TestAdvisoryPointersNameOnlyReachableCompleteLocations(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	const path, handle = "@output/advisories/a.txt", "advisory#3"
	for name, reach := range pointerReaches() {
		canFile, canRecall := reach.CanReadOutputFile(), canRecallHandle(reach)
		for _, out := range []string{"", path} {
			for _, h := range []string{"", handle} {
				hasFile, hasRecall := canFile && out != "", canRecall && h != ""
				for _, reason := range []string{"", "unavailable", "quota_exceeded"} {
					seen := map[[2]bool]pointerPair{}
					for _, complete := range []bool{false, true} {
						for _, recallComplete := range []bool{false, complete} {
							ret := advisoryRetentionResult{outputPath: out, evidenceHandle: h, complete: complete, recallComplete: recallComplete, unavailableReason: reason}
							long, short := renderAdvisoryPointers(t.Context(), reach, ret)
							seen[[2]bool{complete, recallComplete}] = pointerPair{long, short}
							wantHandle := hasRecall && (!hasFile || recallComplete)
							if strings.Contains(long, path) != hasFile || strings.Contains(long, handle) != wantHandle {
								t.Fatalf("%s %+v: long pointer %q (path %v, handle %v)", name, ret, long, hasFile, wantHandle)
							}
							if strings.Contains(short, path) != hasFile || strings.Contains(short, handle) && !wantHandle {
								t.Fatalf("%s %+v: short pointer %q", name, ret, short)
							}
							if (long == "") != (!hasFile && !hasRecall) || (short == "") != (long == "") {
								t.Fatalf("%s %+v: pointers %q / %q", name, ret, long, short)
							}
						}
					}
					if hasFile && seen[[2]bool{true, false}] == seen[[2]bool{false, false}] {
						t.Fatalf("%s: file pointer ignores completeness: %+v", name, seen[[2]bool{true, false}])
					}
					if !hasFile && hasRecall && seen[[2]bool{true, true}] == seen[[2]bool{true, false}] {
						t.Fatalf("%s: recall pointer ignores one-read completeness: %+v", name, seen[[2]bool{true, true}])
					}
				}
			}
		}
	}
}
