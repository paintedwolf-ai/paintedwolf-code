package prompts

import (
	"github.com/lycaon/lycaon/internal/configdir"
	"os"
)

// The model trial affects teaching only. Neither provider input nor command
// environment can opt an installed release into an unqualified explanation.
type DatabaseDiscovery string

const (
	DatabaseTrialEnv                      = "PW_DATABASE_TRIAL"
	DatabaseAbsent      DatabaseDiscovery = "absent"
	DatabaseUndisclosed DatabaseDiscovery = "undisclosed"
	DatabaseNames       DatabaseDiscovery = "names"
	DatabasePurpose     DatabaseDiscovery = "purpose"
	DatabaseWorked      DatabaseDiscovery = "worked"
)

type databaseRoute struct{ provider, model string }

// Add an exact route only after its installed, paired evaluations pass.
var qualifiedDatabaseRoutes = map[databaseRoute]DatabaseDiscovery{}

func DatabaseDiscoveryFor(provider, model string) DatabaseDiscovery {
	if configdir.IsHarnessChannel() {
		switch choice := DatabaseDiscovery(os.Getenv(DatabaseTrialEnv)); choice {
		case DatabaseAbsent, DatabaseUndisclosed, DatabaseNames, DatabasePurpose, DatabaseWorked:
			return choice
		}
	}
	if provider != "" && model != "" {
		if choice, ok := qualifiedDatabaseRoutes[databaseRoute{provider, model}]; ok {
			return choice
		}
	}
	return DatabaseNames
}
