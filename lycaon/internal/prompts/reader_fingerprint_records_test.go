package prompts

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Prompts and skill lists are reused by fingerprint, so readers that may read
// different records, or address them differently, never share one.
func TestReaderFingerprintSeparatesRecordReach(t *testing.T) {
	profiles, err := declaredToolProfiles(nil)
	testutil.FailErr(t, "load shipped profiles", err)
	type projection struct {
		label    string
		facts    map[string]any
		readable []recordrelations.Name
	}
	narrowed := 0
	for _, profile := range profiles {
		seen := map[string]projection{}
		var open []recordrelations.Name
		for _, denied := range append([]recordrelations.Kind{""}, recordrelations.Kinds()...) {
			for _, operand := range []string{`"$db/records.db"`, `"$db_2/records.db"`} {
				reader, err := NewReader(HostFacts{
					Profiles:          profiles,
					RootCount:         1,
					DeniedRecordKinds: map[recordrelations.Kind]bool{denied: denied != ""},
					RecordsDatabase:   operand,
				}, TurnProjection{ProfileID: profile.ID, Declared: true})
				testutil.FailErr(t, "build "+profile.ID, err)
				got := projection{label: string(denied) + " at " + operand, facts: reader.Facts()}
				for _, rel := range recordrelations.All() {
					if reader.CanReadRecordRelation(rel.Name) {
						got.readable = append(got.readable, rel.Name)
					}
				}
				if denied == "" {
					open = got.readable
				} else if len(got.readable) < len(open) {
					narrowed++
				}
				prior, shared := seen[reader.Fingerprint()]
				if shared && (!reflect.DeepEqual(prior.facts, got.facts) || !reflect.DeepEqual(prior.readable, got.readable)) {
					t.Errorf("%s: denying %q and denying %q share a fingerprint but differ in facts or readable records", profile.ID, prior.label, got.label)
				}
				seen[reader.Fingerprint()] = got
			}
		}
	}
	if narrowed == 0 {
		t.Fatal("denying a record kind narrowed no shipped profile")
	}
}
