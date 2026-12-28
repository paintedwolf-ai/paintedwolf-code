package specsync

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
)

func backgroundTerminationReasonsMatch(r *invariants.Run) {
	enums, err := spec(r).Enums()
	must(r, "list OpenAPI enums", err)
	r.Expect(len(enums["BackgroundProcessTerminationReason"]), "wire background process termination reasons")
	host := stringConsts(r, "internal/bgprocess", "TerminationReason")
	var reasons []snib.Item
	for name, value := range host {
		reasons = append(reasons, snib.GoItem(value, r.Declaration("internal/bgprocess", name).Pos))
	}
	r.ExactCoverage("agree_1", snib.Side{Name: "wire termination reasons", Items: wireSchemas(r).Child(r, "BackgroundProcessTerminationReason", "enum").Items(r)},
		snib.Side{Name: "background process termination reasons", Items: reasons},
	)
}
