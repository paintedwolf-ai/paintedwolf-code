package gitexec

import (
	"strings"
	"testing"
)

// Every key the audit refuses, in every way config text can spell it, must reach the audit.
func TestRepoConfigPrefilterAdmitsEveryRefusedKey(t *testing.T) {
	type key struct{ section, subsection, variable string }
	var keys []key
	for _, fixed := range refusedFixedKeys {
		section, variable, _ := strings.Cut(fixed, ".")
		keys = append(keys, key{section: section, variable: variable})
	}
	for _, family := range executableSubsectionFamilies {
		for _, variable := range family.Variables {
			keys = append(keys, key{family.Section, "Sample-Name", variable})
		}
	}
	for _, k := range keys {
		canonical := k.section + "." + k.variable
		if k.subsection != "" {
			canonical = k.section + "." + k.subsection + "." + k.variable
		}
		if len(classifyRepoConfigKeys([]byte(canonical+"\x00"))) == 0 {
			t.Fatalf("the audit does not refuse %s", canonical)
		}
		header := "[" + k.section + "]"
		legacy := header
		if k.subsection != "" {
			header = "[" + k.section + " \"" + k.subsection + "\"]"
			legacy = "[" + k.section + "." + k.subsection + "]"
		}
		forms := []string{
			header + "\n\t" + k.variable + " = x\n",
			legacy + "\n\t" + k.variable + " = x\n",
			strings.ToUpper(header) + " " + strings.ToUpper(k.variable) + "=x ; comment\n",
			header + " # comment\n" + k.variable + "\n",
		}
		for _, form := range forms {
			if !mayContainUnsafeRepoConfig([]byte(form)) {
				t.Fatalf("prefilter skips the audit for %s written as %q", canonical, form)
			}
		}
	}
}
