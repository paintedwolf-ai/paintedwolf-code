package hostfact

import (
	"slices"
	"testing"
)

func TestRolesAndHelpers(t *testing.T) {
	if !ValidRole(RoleCoordinator) || !ValidRole(RoleWorker) || ValidRole("unknown") {
		t.Fatal("ValidRole mismatch")
	}
	if !slices.Equal(AllRoles(), []string{RoleCoordinator, RoleWorker}) {
		t.Fatalf("AllRoles = %v", AllRoles())
	}
	if !RolesCoverAll(map[string]bool{RoleCoordinator: true, RoleWorker: true}) {
		t.Fatal("RolesCoverAll should be true when both roles covered")
	}
	if RolesCoverAll(map[string]bool{RoleCoordinator: true}) {
		t.Fatal("RolesCoverAll should be false when worker missing")
	}
	got := NormalizeSortedUnique([]string{" b ", "a", "", "b", "a"})
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("NormalizeSortedUnique = %v", got)
	}
	empty := []string{}
	clonedEmpty, ok := CloneValue(empty).([]string)
	if !ok || clonedEmpty == nil || len(clonedEmpty) != 0 {
		t.Fatalf("CloneValue([]string{}) = %#v", clonedEmpty)
	}
	var nilSlice []string
	clonedNil, ok := CloneValue(nilSlice).([]string)
	if !ok || clonedNil != nil {
		t.Fatalf("CloneValue(nil []string) = %#v", clonedNil)
	}
}
