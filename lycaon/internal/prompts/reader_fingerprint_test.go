package prompts

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Prompts and skill lists are reused by fingerprint, so readers that share one
// answer every question a render can ask in the same way.
func TestReadersSharingAFingerprintRenderAlike(t *testing.T) {
	profiles, err := declaredToolProfiles(nil)
	testutil.FailErr(t, "load shipped profiles", err)
	narrowed := 0
	for _, profile := range profiles {
		seen := map[string]Reader{}
		var open int
		for _, denied := range append([]recordrelations.Kind{""}, slices.Sorted(maps.Keys(recordrelations.AllKinds()))...) {
			grant := profile
			if denied != "" {
				grant.Records = []recordrelations.Kind{}
				for _, kind := range slices.Sorted(maps.Keys(recordrelations.AllKinds())) {
					if kind != denied && sandbox.ProfileRecordKinds(profile)[kind] {
						grant.Records = append(grant.Records, kind)
					}
				}
			}
			for _, operand := range []string{`"$db/records.db"`, `"$db_2/records.db"`} {
				reader, err := NewReader(HostFacts{
					Profiles:  []sandbox.ToolProfile{grant},
					RootCount: 1,

					RecordsDatabase: operand,
					SessionMode:     "agent",
				}, TurnProjection{ProfileID: profile.ID, Declared: true})
				testutil.FailErr(t, "build "+profile.ID, err)
				readable := 0
				for _, rel := range recordrelations.All() {
					if reader.CanQueryTable(string(rel.Name)) {
						readable++
					}
				}
				if denied == "" {
					open = readable
				} else if readable < open {
					narrowed++
				}
				for _, bound := range []Reader{
					reader,
					reader.WithVision(true),
					reader.WithWorkspaceRoots([]map[string]any{{"database": "a"}}),
					reader.WithWorkspaceRoots([]map[string]any{{"database": "b"}}),
				} {
					prior, shared := seen[bound.Fingerprint()]
					if shared && !reflect.DeepEqual(prior.view, bound.view) {
						t.Errorf("%s with %q denied at %s shares a fingerprint with a reader that renders differently", profile.ID, denied, operand)
					}
					seen[bound.Fingerprint()] = bound
				}
			}
		}
	}
	for i := range reflect.TypeFor[readerView]().NumField() {
		if field := reflect.TypeFor[readerView]().Field(i); !field.IsExported() || field.Tag.Get("json") != "" {
			t.Errorf("the fingerprint does not cover %s", field.Name)
		}
	}
	if narrowed == 0 {
		t.Fatal("denying a record kind narrowed no shipped profile")
	}
}
