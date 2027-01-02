package invariants_test

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
	"github.com/lycaon/lycaon/test/contract/invariants/classification"
	"github.com/lycaon/lycaon/test/contract/invariants/closure"
	"github.com/lycaon/lycaon/test/contract/invariants/densource"
	"github.com/lycaon/lycaon/test/contract/invariants/enumclosure"
	"github.com/lycaon/lycaon/test/contract/invariants/errortext"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/messageclassifier"
	"github.com/lycaon/lycaon/test/contract/invariants/outbox"
	"github.com/lycaon/lycaon/test/contract/invariants/providerboundary"
	"github.com/lycaon/lycaon/test/contract/invariants/refusalwrites"
	"github.com/lycaon/lycaon/test/contract/invariants/renderedsurface"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
	"github.com/lycaon/lycaon/test/contract/invariants/sqlschema"
	"github.com/lycaon/lycaon/test/contract/invariants/untypedboundary"
	"github.com/lycaon/lycaon/test/contract/invariants/vendorpin"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabsets"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabtype"
)

// Refusal writes come first: their call graph is the largest temporary, and it
// has to fit beside the syntax and types that the later families keep. The
// other families that read the typed program follow, so the catalog families
// reuse it. The prompt-render family runs in its own package's binary; see
// promptrender.TestPromptRenderInvariants.
var families = []invariants.Family{
	refusalwrites.Family,
	forbiddencalls.Family,
	specsync.Family,
	sqlschema.Family,
	outbox.Family,
	outbox.RunFamily,
	enumclosure.Family,
	closure.Family,
	failclosed.Family,
	untypedboundary.Family,
	vocabsets.Family,
	errortext.Family,
	messageclassifier.Family,
	providerboundary.Family,
	renderedsurface.Family,
	vocabtype.Family,
	catalogload.Family,
	vendorpin.Family,
	densource.Family,
	classification.Family,
	publicationFamily,
}
