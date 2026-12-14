package oar

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/configlayout"
)

// The declaration-reference audit asserts the structural invariant over the
// host fact vocabulary: every declared host fact must have a registered,
// validated typed production binding. Textual occurrences in Go source,
// Markdown documentation, comments, or test fixtures never establish a live
// binding, while valid extension-only observations with a production binding
// pass even when no shipped rule consumes them.

// UnreferencedDeclaredFacts returns declared host facts from oar-profile.yaml
// under moduleRoot that lack a registered typed production binding.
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

// AuditDeclarationReferences runs the invariant from the current process and
// returns declared host facts that lack a typed production binding, locating
// the module root from the working directory.
func AuditDeclarationReferences() ([]string, error) {
	root := configlayout.FindModuleRoot()
	if root == "" {
		return nil, fmt.Errorf("module root not found from working directory")
	}
	return UnreferencedDeclaredFacts(root)
}
