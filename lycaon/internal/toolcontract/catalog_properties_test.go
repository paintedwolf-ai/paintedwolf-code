package toolcontract

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
)

func TestCatalogPropertiesMatchManifest(t *testing.T) {
	cfg, err := nativemanifest.Load()
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	for _, name := range ContractNames() {
		contract, ok := Lookup(name)
		if !ok {
			t.Fatalf("Lookup(%q) missing", name)
		}
		if !slices.Equal(contract.PaginatedArguments, cfg.PaginatedArguments[name]) {
			t.Errorf("%s PaginatedArguments = %v, want %v", name, contract.PaginatedArguments, cfg.PaginatedArguments[name])
		}
		if contract.KeystrokeArg != cfg.KeystrokeArg[name] {
			t.Errorf("%s KeystrokeArg = %q, want %q", name, contract.KeystrokeArg, cfg.KeystrokeArg[name])
		}
		if !slices.Equal(contract.DisplayOnlyArgs, cfg.DisplayOnlyArgs[name]) {
			t.Errorf("%s DisplayOnlyArgs = %v, want %v", name, contract.DisplayOnlyArgs, cfg.DisplayOnlyArgs[name])
		}
		if contract.ProgramResultVersion != cfg.ProgramResultVersion[name] {
			t.Errorf("%s ProgramResultVersion = %d, want %d", name, contract.ProgramResultVersion, cfg.ProgramResultVersion[name])
		}
		if got, want := ProgramResultTool(name), IsClass(name, ClassProgramExecution) || CommandFormTool(name); got != want {
			t.Errorf("ProgramResultTool(%q) = %v, want %v", name, got, want)
		}
		if !IsOwner(name, contract.Owner) {
			t.Errorf("IsOwner(%q, %q) = false", name, contract.Owner)
		}
		if !slices.Contains(ToolsByOwner(contract.Owner), name) {
			t.Errorf("ToolsByOwner(%q) missing %q", contract.Owner, name)
		}
	}
	for _, family := range cfg.FamilyIDs() {
		if got, want := FamilyMembers(family), cfg.FamilyMembers(family); !slices.Equal(got, want) {
			t.Errorf("FamilyMembers(%q) = %v, want %v", family, got, want)
		}
	}
}
