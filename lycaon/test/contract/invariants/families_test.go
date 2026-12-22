package invariants_test

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
	"github.com/lycaon/lycaon/test/contract/invariants/closure"
	"github.com/lycaon/lycaon/test/contract/invariants/densource"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/outbox"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
	"github.com/lycaon/lycaon/test/contract/invariants/sqlschema"
	"github.com/lycaon/lycaon/test/contract/invariants/surfacematrix"
	"github.com/lycaon/lycaon/test/contract/invariants/vendorpin"
)

// The prompt-render family runs in its own package's binary; see
// promptrender.TestPromptRenderInvariants.
var families = []invariants.Family{
	forbiddencalls.Family,
	specsync.Family,
	sqlschema.Family,
	outbox.Family,
	enumclosure.Family,
	closure.Family,
	catalogload.Family,
	surfacematrix.Family,
	vendorpin.Family,
	densource.Family,
}
