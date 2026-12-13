package main

import "testing"

func TestValidateGroupsRefusesMalformedDeclarations(t *testing.T) {
	declared := map[string]string{"open": "Still running."}
	cases := []struct {
		name string
		def  EnumDef
	}{
		{"group name not snake_case", EnumDef{Name: "Status", Groups: map[string]string{"Open": "Still running."}, Values: []EnumValue{{ID: "a", Groups: []string{"Open"}}}}},
		{"group without property", EnumDef{Name: "Status", Groups: map[string]string{"open": " "}, Values: []EnumValue{{ID: "a", Groups: []string{"open"}}}}},
		{"value names undeclared group", EnumDef{Name: "Status", Groups: declared, Values: []EnumValue{{ID: "a", Groups: []string{"open", "closed"}}}}},
		{"value names group twice", EnumDef{Name: "Status", Groups: declared, Values: []EnumValue{{ID: "a", Groups: []string{"open", "open"}}}}},
		{"group without values", EnumDef{Name: "Status", Groups: declared, Values: []EnumValue{{ID: "a"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.def.validateGroups(); err == nil {
				t.Fatal("validateGroups accepted a malformed declaration")
			}
		})
	}
}

func TestGroupValuesRefusesAnUndeclaredGroup(t *testing.T) {
	def := EnumDef{Name: "Status", Groups: map[string]string{"open": "Still running."}, Values: []EnumValue{{ID: "a", Groups: []string{"open"}}, {ID: "b"}}}
	if _, err := def.groupValues("closed"); err == nil {
		t.Fatal("groupValues accepted an undeclared group")
	}
	members, err := def.groupValues("open")
	if err != nil || len(members) != 1 || members[0].ID != "a" {
		t.Fatalf("groupValues(open) = %v, %v", members, err)
	}
}
