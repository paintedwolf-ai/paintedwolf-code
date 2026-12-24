package progress

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// The rows take exactly the states and kinds the plan knows.
func TestPlanRowsTakeThePlansVocabulary(t *testing.T) {
	closed := func(relation recordrelations.Name, column string) []string {
		rel, ok := recordrelations.Lookup(string(relation))
		if !ok || rel.Write == nil {
			t.Fatalf("%s takes no writes", relation)
		}
		return slices.Sorted(slices.Values(rel.Write.Columns[column].Values))
	}
	for _, state := range closed(recordrelations.Plan, "state") {
		if !isValidState(state) {
			t.Errorf("the plan has no state %q", state)
		}
	}
	for _, state := range []string{ProgressStatePending, ProgressStateDone, ProgressStateNA, ProgressStateOptional} {
		if !slices.Contains(closed(recordrelations.Plan, "state"), state) {
			t.Errorf("rows cannot be %q", state)
		}
	}
	var kinds, artifacts []string
	for kind := range verificationPredicates {
		kinds = append(kinds, string(kind))
	}
	for _, kind := range AllVerificationArtifactKindValues() {
		artifacts = append(artifacts, string(kind))
	}
	slices.Sort(kinds)
	slices.Sort(artifacts)
	if got := closed(recordrelations.PlanChecks, "kind"); !slices.Equal(got, kinds) {
		t.Errorf("check kinds %v, the plan has %v", got, kinds)
	}
	if got := closed(recordrelations.PlanChecks, "artifact_kind"); !slices.Equal(got, artifacts) {
		t.Errorf("artifact kinds %v, the plan has %v", got, artifacts)
	}
}

// An item goes where it was put, and the items nobody placed keep their order.
func TestArrangeKeepsPlacesAndOrder(t *testing.T) {
	for seed := range uint64(500) {
		rng := rand.New(rand.NewPCG(seed, 1))
		var kept, added []Row
		placed := map[string]int64{}
		total := 1 + rng.IntN(8)
		places := rng.Perm(total)
		for i := range total {
			r := Row{ID: fmt.Sprintf("p%d", i+1), State: ProgressStatePending}
			if rng.IntN(2) == 0 {
				kept = append(kept, r)
			} else {
				added = append(added, r)
			}
			if rng.IntN(3) == 0 {
				placed[r.ID] = int64(places[i] + 1)
			}
		}
		got := arrange(slices.Clone(kept), slices.Clone(added), placed)
		if len(got) != total {
			t.Fatalf("seed %d: %d of %d items left", seed, len(got), total)
		}
		var free, want []string
		for _, r := range slices.Concat(kept, added) {
			if _, ok := placed[r.ID]; !ok {
				want = append(want, r.ID)
			}
		}
		for i, r := range got {
			if at, ok := placed[r.ID]; ok && at != int64(i+1) {
				t.Fatalf("seed %d: %s stands at %d, was put at %d", seed, r.ID, i+1, at)
			} else if !ok {
				free = append(free, r.ID)
			}
		}
		if !slices.Equal(free, want) {
			t.Fatalf("seed %d: the others stand %v, were %v", seed, free, want)
		}
	}
}
