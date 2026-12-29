package extpacks

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/config"
)

// platformCatalogs are catalogs only the platform pack declares. A relation
// states what the host recorded and can earn evidence credit, so no other
// pack may add one.
var platformCatalogs = []config.Rel{config.RecordRelations}

func refusePlatformCatalogs(contributions map[string][]UnitContribution) (map[string][]UnitContribution, []Diagnostic) {
	var diags []Diagnostic
	for _, rel := range platformCatalogs {
		id := UnitIDFor(PlatformPackID, strings.TrimPrefix(string(rel), string(config.Platform)+"/"))
		var kept []UnitContribution
		for _, c := range contributions[id] {
			if c.PackID == PlatformPackID {
				kept = append(kept, c)
				continue
			}
			diags = append(diags, Diagnostic{
				Code:   DiagPlatformCatalogRefused,
				UnitID: id,
				PackID: c.PackID,
				Message: fmt.Sprintf("%s ships %s, which only %s declares; nothing in it is loaded",
					c.PackID, id, PlatformPackID),
			})
		}
		if len(kept) == 0 {
			delete(contributions, id)
		} else {
			contributions[id] = kept
		}
	}
	return contributions, diags
}
