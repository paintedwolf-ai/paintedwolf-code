package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/hostfact"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/pkg/api"
)

// factValues closes the literal vocabulary of string facts; facts absent here
// accept any literal.
var factValues = map[string]map[string]struct{}{
	"batch_phase": setOf(batch.AllPhases()...),
	"phase":       setOf("plan", "execute", "verify", "report", "completed", "review", "drafting", "building", "approved", "changed", "ready", "rejected"),
	"surface":     surfaceFactVocabulary(),
	"scope_mode":  setOf(string(api.TaskScopeModeRead), string(api.TaskScopeModeWrite)),
	"status":      setOf("queued", "running", "completed", "failed", "canceled", "aborted"),
	"promote_order": setOf(
		string(api.WorkerPromoteOrderIndependent),
		string(api.WorkerPromoteOrderCleanIfFirst),
		string(api.WorkerPromoteOrderSequential),
		string(api.WorkerPromoteOrderCleanAfter),
		string(api.WorkerPromoteOrderUnknown),
	),
	"profile":      setOf("coordinator", "worker", "implementer", "reviewer"),
	"session_role": setOf(hostfact.AllRoles()...),
}

func surfaceFactVocabulary() map[string]struct{} {
	catalog, err := surfacecatalog.Load()
	if err != nil {
		return nil
	}
	ids := catalog.SurfaceIDs()
	out := make(map[string]struct{}, len(ids)+1)
	for _, id := range ids {
		out[id] = struct{}{}
	}
	out[surfacecatalog.NoFolderAllowlistID] = struct{}{}
	return out
}

const rejectionCodeFact = "rejection_code"

func setOf(vals ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		m[v] = struct{}{}
	}
	return m
}

// ValidateConditionFactValues checks == and in literals in a when clause
// against the declared fact vocabularies. A non-empty rejectionCodes closes
// the rejection_code vocabulary.
func ValidateConditionFactValues(source string, rejectionCodes map[string]struct{}) error {
	cmps, err := oarcore.ConditionFactComparisons(source)
	if err != nil {
		return err
	}
	for _, c := range cmps {
		name := strings.TrimPrefix(strings.TrimSpace(c.Fact), "paintedwolf.")
		allowed, ok := factValues[name]
		if name == rejectionCodeFact && len(rejectionCodes) > 0 {
			allowed, ok = rejectionCodes, true
		}
		if !ok {
			continue
		}
		if _, valid := allowed[c.Value]; !valid {
			return fmt.Errorf("fact %q %s %q: value is outside the declared vocabulary", c.Fact, c.Op, c.Value)
		}
	}
	return nil
}
