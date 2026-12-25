package watch

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestWatchRunWatchStateMatchesPersonOwnedPlusDeleted(t *testing.T) {
	want := make([]api.WatchRunWatchState, 0, len(StatePersonOwnedValues())+1)
	for _, s := range StatePersonOwnedValues() {
		want = append(want, api.WatchRunWatchState(s))
	}
	want = append(want, api.WatchRunWatchStateDeleted)

	got := api.AllWatchRunWatchStateValues()
	if !slices.Equal(got, want) {
		t.Fatalf("WatchRunWatchState = %v, want WatchState.person_owned + deleted = %v", got, want)
	}
}
