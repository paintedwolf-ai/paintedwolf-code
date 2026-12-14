package oar

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/configlayout"
)

// UnreferencedDeclaredFacts returns declared host facts in oar-profile.yaml
// that have no compiled production binding in the resolved host binding set.
// Textual occurrences in documentation, comments, YAML prose, or test fixtures
// are never accepted as evidence of a live binding.
func UnreferencedDeclaredFacts(moduleRoot string) ([]string, error) {
	profilePath := filepath.Join(moduleRoot, "config", "packs", "painted-wolf",
		"platform", "host", "anchors", "oar-profile.yaml")
	profile, err := LoadEngineDeclaration(profilePath)
	if err != nil {
		return nil, err
	}
	env, err := profile.Environment()
	if err != nil {
		return nil, err
	}
	regs, err := buildHostBindingRegistrations(profile, env)
	if err != nil {
		return nil, err
	}
	set, err := AssembleBindings(env, regs, AssemblyOptions{RequireComplete: false})
	if err != nil {
		return nil, err
	}

	var unbound []string
	for _, hf := range profile.HostFacts {
		name := strings.TrimSpace(hf.Name)
		if name == "" {
			continue
		}
		if len(set.FactBindings(name)) == 0 {
			unbound = append(unbound, name)
		}
	}
	sort.Strings(unbound)
	return unbound, nil
}

// AuditDeclarationReferences runs the compiled-binding invariant from the
// current process and returns any declared host facts lacking a production
// binding, locating the module root from the working directory.
func AuditDeclarationReferences() ([]string, error) {
	root := configlayout.FindModuleRoot()
	if root == "" {
		return nil, fmt.Errorf("module root not found from working directory")
	}
	return UnreferencedDeclaredFacts(root)
}
