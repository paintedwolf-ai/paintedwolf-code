package prompts

import (
	"slices"
	"strings"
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
	allLabels := map[string]string{}
	var ordered []string
	for _, entry := range capabilityLabels {
		if strings.TrimSpace(entry.label) == "" {
			t.Fatalf("blank capability label for %q", entry.id)
		}
		if prevID, dup := allLabels[entry.label]; dup {
			t.Fatalf("duplicate capability label %q for %q and %q", entry.label, prevID, entry.id)
		}
		allLabels[entry.label] = entry.id
		if len(byRole[entry.id]) > 0 {
			labels[entry.id] = entry.label
			ordered = append(ordered, entry.label)
		}
	}
	for _, role := range roles {
		group := byRole[role]
		if len(group) == 0 {
			continue
		}
		mixed := append(slices.Concat(group, group), controls...)
		if got := RequestableCapabilities(mixed); labels[role] == "" || !slices.Equal(got, []string{labels[role]}) {
			t.Errorf("requestable role %q, %d launchers: labels %v", role, len(group), got)
		}
	}

	commandOnly := RequestableCapabilities(append([]RequestableToolView{{Name: toolcontract.ToolCommand, Role: toolpresentation.RoleCommand}}, controls...))
	terminalOnly := RequestableCapabilities(append([]RequestableToolView{{Name: toolcontract.ToolTerminalOpen, Role: toolpresentation.RoleCommand}}, controls...))
	combined := RequestableCapabilities(append([]RequestableToolView{
		{Name: toolcontract.ToolCommand, Role: toolpresentation.RoleCommand},
		{Name: toolcontract.ToolTerminalOpen, Role: toolpresentation.RoleCommand},
	}, controls...))
	if len(commandOnly) != 1 || strings.TrimSpace(commandOnly[0]) == "" {
		t.Fatalf("command-only launcher capability = %v, want single nonblank label", commandOnly)
	}
	if len(terminalOnly) != 1 || strings.TrimSpace(terminalOnly[0]) == "" {
		t.Fatalf("terminal-only launcher capability = %v, want single nonblank label", terminalOnly)
	}
	if !slices.Equal(combined, []string{labels[toolpresentation.RoleCommand]}) {
		t.Fatalf("combined command+terminal capability = %v, want [%q]", combined, labels[toolpresentation.RoleCommand])
	}
	if commandOnly[0] == terminalOnly[0] || commandOnly[0] == combined[0] || terminalOnly[0] == combined[0] {
		t.Fatalf("singleton and combined command labels must be distinct: command=%q terminal=%q combined=%q", commandOnly[0], terminalOnly[0], combined[0])
	}

	slices.Reverse(rows)
	if got := RequestableCapabilities(rows); !slices.Equal(got, ordered) {
		t.Fatalf("mixed roster changed capability order: %v, want %v", got, ordered)
	}
}
