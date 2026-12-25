package extpacks

import (
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/skills"
)

var shippedToolManifest = sync.OnceValues(nativemanifest.Load)

// unknownNeedDiagnostics warns of the tools and tables in a skill's metadata
// that no session can have, such as a misspelled name or a table name that both
// kinds of database use. They would withhold the skill without a word.
func unknownNeedDiagnostics(sk skills.Skill) []Diagnostic {
	var unknown []string
	if tools := sk.AnyOfTools(); len(tools) > 0 {
		if manifest, err := shippedToolManifest(); err == nil {
			for _, name := range tools {
				if !toolExists(manifest, name) {
					unknown = append(unknown, fmt.Sprintf("tool %q", name))
				}
			}
		}
	}
	for _, name := range sk.AnyOfRelations() {
		if !recordrelations.IsQueryTable(name) {
			unknown = append(unknown, fmt.Sprintf("table %q", name))
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	return []Diagnostic{{
		Code:    DiagSkillNeedUnknown,
		Message: fmt.Sprintf("Skill %q depends on names that no session can have: %s.", sk.Name, strings.Join(unknown, ", ")),
		UnitID:  sk.UnitID,
		PackID:  sk.PackID,
	}}
}

func toolExists(manifest nativemanifest.Config, name string) bool {
	if manifest.KnownTool(name) || manifest.HasHostProducedTool(name) {
		return true
	}
	for _, prefix := range manifest.RuntimeRegisteredPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
