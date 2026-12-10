package workeroutcomes

import (
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSummaryStatusDependsOnlyOnDeclaredStatuses(t *testing.T) {
	declaredInputs := []string{"", "unrecognized"}
	for _, status := range api.AllWorkerStatusValues() {
		declaredInputs = append(declaredInputs, string(status))
	}
	for _, status := range api.AllWorkerSummaryStatusValues() {
		declaredInputs = append(declaredInputs, string(status))
	}
	legInputs := append([]string{""}, workercompletion.LegStatuses()...)
	for _, declared := range declaredInputs {
		for _, leg := range legInputs {
			got, err := declaredSummaryStatus(declared, leg)
			_, known := api.ParseWorkerSummaryStatus(declared)
			switch {
			case known:
				if err != nil || got != declared {
					t.Errorf("declared %q leg %q = %q, %v; want the declared status", declared, leg, got, err)
				}
			case declared != "":
				if err == nil {
					t.Errorf("declared %q leg %q = %q; want refusal", declared, leg, got)
				}
			case leg != "":
				if err != nil || got != workercloseout.StateFromLegStatus(leg) || got == "" {
					t.Errorf("leg %q = %q, %v; want its settlement status", leg, got, err)
				}
			default:
				if err == nil {
					t.Errorf("no declared status = %q; want refusal", got)
				}
			}
		}
	}
}
