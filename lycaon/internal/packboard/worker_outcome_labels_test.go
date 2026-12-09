package packboard_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerOutcomeLabelsKeepDeclaredOrderAndNameUndeclaredStatuses(t *testing.T) {
	counts := packboard.WorkerOutcomeCounts{"undeclared": 2}
	var want []string
	for i, status := range api.WorkerLegOutcomes() {
		counts[status] = i + 1
		want = append(want, fmt.Sprintf("%d %s", i+1, status))
	}
	want = append(want, "2 undeclared")
	if got := counts.Labels(); !slices.Equal(got, want) {
		t.Fatalf("labels = %v, want %v", got, want)
	}
}
