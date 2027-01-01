package pathrule

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// An approval of one entry does not open what is later put below it.
func TestOpenEntryOpensThePlaceAlone(t *testing.T) {
	asked := Rule{Below: "/", Pattern: "/p/asked", Asks: true}
	for _, tc := range []struct {
		name          string
		rule          Rule
		place, inside bool
	}{
		{"nothing approved", asked, true, true},
		{"entry", asked.OpenEntry("/p/asked/new", Write), false, true},
		{"with its contents", asked.Open("/p/asked/new", Write), false, false},
	} {
		compiled, err := tc.rule.Compile()
		testutil.FailErr(t, "tc.rule.Compile failed", err)
		for _, access := range []Access{Read, Write} {
			if place, inside := compiled.Holds("/p/asked/new", access), compiled.Holds("/p/asked/new/file", access); place != tc.place || inside != tc.inside {
				t.Errorf("%s, access %d: closed %t, inside closed %t; want %t, %t", tc.name, access, place, inside, tc.place, tc.inside)
			}
		}
	}
}

// A pattern that names no place is refused when it is saved, and a saved one
// counts among the rules that do not hold.
func TestAPatternThatNamesNoPlaceIsNotLost(t *testing.T) {
	for pattern, readable := range map[string]bool{
		"/": false, "/..": false, "/a/..": false, "/.": false,
		"/**": true, "notes.txt": true, "a/b": true, "/a": true, "[": true, "..": true, "a/..": true,
	} {
		if err := Readable(pattern); (err == nil) != readable {
			t.Errorf("%q: %v, want readable %t", pattern, err, readable)
		}
		rules := For(pattern, []Folder{{Project: "/home/person/p", Here: "/home/person/p"}})
		for i := range rules {
			rules[i].Asks = true
		}
		if unheld := slices.Contains(Unheld(rules), pattern); unheld == readable {
			t.Errorf("%q: among the rules that do not hold %t, want %t", pattern, unheld, !readable)
		}
	}
}
