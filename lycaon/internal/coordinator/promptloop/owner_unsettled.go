package promptloop

import "errors"

// ErrOwnerUnsettled ends a worker child after a TOOL_OWNER_FAILED batch.
var ErrOwnerUnsettled = errors.New("worker tool subsystem owner unsettled")
