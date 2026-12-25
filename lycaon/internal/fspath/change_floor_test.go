package fspath

import "testing"

// An unchanged observation proves an unchanged entry only when the platform
// promised that any later change must show.
func TestChangeFloorSettlesOnlyEarlierChanges(t *testing.T) {
	const changed = int64(1_700_000_000_123_456_789)
	seen := FileObservation{Known: true, Changed: changed}
	rounded := FileObservation{Known: true, Changed: 1_700_000_000_000_000_000}
	for name, tc := range map[string]struct {
		floor ChangeFloor
		seen  FileObservation
		want  bool
	}{
		"changed before the read":          {ChangeFloor{at: changed + 1, known: true}, seen, true},
		"changed in the read's clock tick": {ChangeFloor{at: changed, known: true}, seen, false},
		"change time after the read":       {ChangeFloor{at: changed - 1, known: true}, seen, false},
		"no promise from the platform":     {ChangeFloor{at: changed + 1}, seen, false},
		"change time rounded to a second":  {ChangeFloor{at: changed + 1, known: true}, rounded, false},
		"no observation":                   {ChangeFloor{at: changed + 1, known: true}, FileObservation{}, false},
	} {
		if got := tc.floor.Settles(tc.seen); got != tc.want {
			t.Errorf("%s: settles = %v, want %v", name, got, tc.want)
		}
	}
}
