package portablepython

import (
	"context"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Databases is an invocation-frozen view. Order contains authorized variable
// names. Roots maps them to private operands never exposed in guest responses.
type Databases struct {
	Order    []string
	Roots    map[string]string
	Broker   shell.Broker
	Budget   relation.Budget
	Scope    func(context.Context) context.Context
	Validate func(context.Context) error
}

// WorkspaceUsage is a value-free record of host work, independent of whether
// Python caught an exception. It contains no identities or guest data.
type WorkspaceUsage struct {
	Requests, Statements, Rows, Partial, Bytes, Refused int
}
