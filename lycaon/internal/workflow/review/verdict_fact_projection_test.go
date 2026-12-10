package review

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestVerdictRejectionsPublishDeclaredDetails(t *testing.T) {
	decl := oar.InstalledEngineDeclaration()
	for _, fact := range decl.HostFacts {
		if fact.ReviewDetail == "" {
			continue
		}
		t.Run(fact.Name, func(t *testing.T) {
			var value any
			switch fact.Type {
			case "string":
				value = fact.ReviewDetail
			case "list<string>":
				value = []string{fact.ReviewDetail}
			case "int":
				value = 17
			default:
				t.Fatalf("unsupported review detail type %q", fact.Type)
			}
			name := strings.TrimPrefix(fact.Name, decl.Host+".")
			for _, present := range []bool{false, true} {
				details := map[string]any{}
				if present {
					details[fact.ReviewDetail] = value
				}
				_, err := rejectSubmitVerdict(tools.ToolContext{}, SubmitVerdictUnavailableCode, "", details)
				reject := toolrejection.AsToolReject(err)
				if reject == nil {
					t.Fatalf("expected verdict rejection, got %v", err)
				}
				got, ok := reject.Data[name]
				if ok != present || present && !reflect.DeepEqual(got, value) {
					t.Fatalf("projected %s = (%v, %v), present = %v", name, got, ok, present)
				}
			}
			_, err := rejectSubmitVerdict(tools.ToolContext{}, SubmitVerdictUnavailableCode, "", map[string]any{fact.ReviewDetail: false})
			if err == nil || toolrejection.AsToolReject(err) != nil {
				t.Fatalf("invalid detail type produced %v", err)
			}
		})
	}
}
