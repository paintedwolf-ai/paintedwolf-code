package prompts

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
)

func TestRequestableCapabilitiesCoversEveryDeclaredRole(t *testing.T) {
	roles := toolpresentation.AllRoles()
	rows, err := RequestableTools(toolcontract.ContractNames(), nil)
	if err != nil || len(rows) == 0 || len(roles) == 0 {
		t.Fatalf("requestable inventory: %d roles, %d rows, %v", len(roles), len(rows), err)
	}
	var controls []RequestableToolView
	byRole := map[string][]RequestableToolView{}
	for _, row := range rows {
		if toolcontract.ResourceControl(row.Name) {
			controls = append(controls, row)
		} else {
			byRole[row.Role] = append(byRole[row.Role], row)
		}
	}
	if len(controls) == 0 || len(RequestableCapabilities(controls)) != 0 {
		t.Fatal("resource controls must exist but cannot advertise a launcher")
	}
	labels := map[string]string{}
	var ordered []string
	for _, entry := range capabilityLabels {
		if slices.Contains(roles, entry.id) {
			if entry.label == "" || slices.Contains(ordered, entry.label) {
				t.Fatalf("empty or ambiguous capability for %q", entry.id)
			}
			labels[entry.id] = entry.label
			ordered = append(ordered, entry.label)
		}
	}
	for _, role := range roles {
		group := byRole[role]
		mixed := append(slices.Concat(group, group), controls...)
		if got := RequestableCapabilities(mixed); len(group) == 0 || labels[role] == "" || !slices.Equal(got, []string{labels[role]}) {
			t.Errorf("requestable role %q, %d launchers: labels %v", role, len(group), got)
		}
	}
	slices.Reverse(rows)
	if got := RequestableCapabilities(rows); !slices.Equal(got, ordered) {
		t.Fatalf("mixed roster changed capability order: %v, want %v", got, ordered)
	}
}
