package prompts

import (
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/configdir"
)

// The model trial affects teaching only. Neither provider input nor command
// environment can opt an installed release into an unqualified explanation.
type DatabaseDiscovery string

const (
	DatabaseTrialEnv                      = "PW_DATABASE_TRIAL"
	DatabaseAbsent      DatabaseDiscovery = "absent"
	DatabaseUndisclosed DatabaseDiscovery = "undisclosed"
	DatabaseIndex       DatabaseDiscovery = "index"
	DatabaseNames       DatabaseDiscovery = "names"
	DatabasePurpose     DatabaseDiscovery = "purpose"
	DatabaseWorked      DatabaseDiscovery = "worked"
	DatabaseCompact     DatabaseDiscovery = "compact"
	DatabaseNoPurpose   DatabaseDiscovery = "compact-no-purpose"
	DatabaseNoDiscovery DatabaseDiscovery = "compact-no-discovery"
	DatabaseNoCoverage  DatabaseDiscovery = "compact-no-coverage"
	DatabaseWithExample DatabaseDiscovery = "compact-example"
	DatabaseWithScope   DatabaseDiscovery = "compact-scope"
	DatabaseDirect      DatabaseDiscovery = "compact-direct"
)

// DatabaseTrials lists the variants accepted by the development harness.
// It is independent of route qualification, which remains opt-in.
func DatabaseTrials() []DatabaseDiscovery {
	return []DatabaseDiscovery{DatabaseAbsent, DatabaseUndisclosed, DatabaseIndex, DatabaseNames, DatabasePurpose, DatabaseCompact, DatabaseNoPurpose, DatabaseNoDiscovery, DatabaseNoCoverage, DatabaseWithExample, DatabaseWithScope, DatabaseDirect, DatabaseWorked}
}

type databaseRoute struct{ provider, model string }

// Add an exact route only after its installed, paired evaluations pass.
var qualifiedDatabaseRoutes = map[databaseRoute]DatabaseDiscovery{}

func DatabaseDiscoveryFor(provider, model string) DatabaseDiscovery {
	if configdir.IsHarnessChannel() {
		if choice := DatabaseDiscovery(os.Getenv(DatabaseTrialEnv)); slices.Contains(DatabaseTrials(), choice) {
			return choice
		}
	}
	if provider != "" && model != "" {
		if choice, ok := qualifiedDatabaseRoutes[databaseRoute{provider, model}]; ok {
			return choice
		}
	}
	return DatabaseIndex
}
