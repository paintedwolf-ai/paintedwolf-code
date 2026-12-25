package toolcontract

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// No read-only mode can leave open where its result comes from, and no other
// mode can claim a source.
func TestCatalogRefusesAModeWithoutItsResultSource(t *testing.T) {
	catalog, err := ReadOnlyLanguageV1()
	testutil.FailErr(t, "catalog", err)
	readOnly := commandEffectBit(CommandReadOnly)
	for _, spec := range catalog.Commands {
		for i, effect := range spec.Effects {
			effects, err := effect.CommandEffects(&readOnly)
			testutil.FailErr(t, spec.Name+" "+effect.Mode, err)
			changed := cloneCommandSpecification(spec)
			if changed.Effects[i].ResultFrom = ""; effects != readOnly {
				changed.Effects[i].ResultFrom = ResultFromFiles
			}
			if changed.validateDeclarations() == nil {
				t.Errorf("%s %s loads with result source %q", spec.Name, effect.Mode, changed.Effects[i].ResultFrom)
			}
		}
	}
}
