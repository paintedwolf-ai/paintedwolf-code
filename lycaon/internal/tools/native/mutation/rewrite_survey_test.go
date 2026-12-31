package mutation

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestEditIdenticalReplacementSuppliesConflictFactsWithoutEffects(t *testing.T) {
	h := newHarness(t, map[string]string{"file.txt": "unchanged\n"})
	result := h.run("", "edit", "--path", "file.txt", "--old-string", "unchanged", "--new-string", "unchanged")
	reject := toolrejection.AsToolReject(result.err)
	if reject == nil || reject.Code != policycode.EditArgsConflict {
		t.Fatalf("edit conflict %+v %v", result.result, result.err)
	}
	detail, ok := reject.Data["detail"].(string)
	if !ok || detail == "" || reject.Data["conflict"] != true {
		t.Fatalf("conflict facts %+v", reject.Data)
	}
	if result.result.EffectCertainty != toolcontract.EffectNone || len(h.pins.pins[result.execution]) != 0 || h.read("file.txt") != "unchanged\n" {
		t.Fatalf("conflicting edit reached source capture or publication: %+v", result.result)
	}
}
