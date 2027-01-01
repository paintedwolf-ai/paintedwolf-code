package agentdef

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseSkills(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		yaml      string
		wantAll   bool
		wantNames []string
		wantErr   string
	}{
		{name: "all", yaml: "skills: all\n", wantAll: true},
		{name: "unknown sibling key", yaml: "skills: all\nskills_pinned: [verify-a-change]\n", wantErr: "skills_pinned"},
		{name: "exact", yaml: "skills: [investigate-code-history, verify-a-change]\n", wantNames: []string{"investigate-code-history", "verify-a-change"}},
		{name: "omitted", yaml: "", wantNames: nil},
		{name: "empty", yaml: "skills: []\n", wantErr: "omit the field"},
		{name: "invalid scalar", yaml: "skills: recommended\n", wantErr: "scalar must be"},
		{name: "invalid name", yaml: "skills: [Bad_Name]\n", wantErr: "invalid skill name"},
		{name: "duplicate", yaml: "skills: [verify-a-change, verify-a-change]\n", wantErr: "duplicate skill name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			profile, err := Parse([]byte("id: worker\ntool_profile: implement\n" + tt.yaml))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if profile.Skills.All != tt.wantAll || !reflect.DeepEqual(profile.Skills.Names, tt.wantNames) {
				t.Fatalf("skills = %#v, want all=%v names=%#v", profile.Skills, tt.wantAll, tt.wantNames)
			}
		})
	}
}

// The tool profile is the only grant, so a tools: key is refused as unknown.
func TestParseRejectsToolsKey(t *testing.T) {
	t.Parallel()
	_, err := Parse([]byte("id: fixture\ntool_profile: reader\ntools:\n  - read\n"))
	if err == nil {
		t.Fatal("Parse accepted a tools: key; the tool profile is the only grant")
	}
	if !strings.Contains(err.Error(), "tools") {
		t.Fatalf("error = %v, want it to name the unknown field", err)
	}
}

// An agent file written for an earlier version loads as if the key were absent.
func TestParseIgnoresRetiredKeys(t *testing.T) {
	const body = "id: a\ntool_profile: explore_readonly\n"
	want, err := Parse([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, line := range []string{"exec_mode: none\n", "exec_mode: allowlisted\n", "exec_mode:\n", "spawn:\n  misconfigure_code: ANY\n", "dispatch_lanes: [read]\n", "dispatch_lanes: [another]\n"} {
		got, err := Parse([]byte(body + line))
		if err != nil {
			t.Fatalf("parse with %q: %v", line, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%q changed the profile: got %+v, want %+v", line, got, want)
		}
	}
}

func TestParseRejectsPaddedClosedValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		field string
		value string
	}{
		{field: "topology_roles", value: " worker "},
		{field: "capabilities", value: " write "},
	} {
		t.Run(tc.field, func(t *testing.T) {
			t.Parallel()
			body := "id: fixture\ntool_profile: explore_readonly\n" + tc.field + ": [\"" + tc.value + "\"]\n"
			_, err := Parse([]byte(body))
			if err == nil {
				t.Fatalf("Parse accepted padded %s value %q", tc.field, tc.value)
			}
			if !strings.Contains(err.Error(), tc.field) || !strings.Contains(err.Error(), tc.value) {
				t.Fatalf("error = %q, want field %q and value %q", err.Error(), tc.field, tc.value)
			}
		})
	}
}

func TestLoadEffectiveClonesProfileSlices(t *testing.T) {
	first, err := LoadEffective()
	if err != nil {
		t.Fatalf("LoadEffective: %v", err)
	}
	var targetID, origRole string
	for i := range first {
		if len(first[i].TopologyRoles) > 0 {
			targetID = first[i].ID
			origRole = first[i].TopologyRoles[0]
			first[i].TopologyRoles[0] = "mutated"
			break
		}
	}
	if targetID == "" {
		t.Fatal("expected at least one catalog agent with a topology role")
	}
	got, ok := ProfileFor(targetID)
	if !ok || len(got.TopologyRoles) == 0 || got.TopologyRoles[0] != origRole {
		t.Fatalf("mutating LoadEffective slice leaked into cache: got %+v, want %q", got.TopologyRoles, origRole)
	}
	got.TopologyRoles[0] = "mutated-again"
	again, ok := ProfileFor(targetID)
	if !ok || len(again.TopologyRoles) == 0 || again.TopologyRoles[0] != origRole {
		t.Fatalf("mutating ProfileFor slice leaked into cache: got %+v, want %q", again.TopologyRoles, origRole)
	}
}
