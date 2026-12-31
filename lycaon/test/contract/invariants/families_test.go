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

// Families that read the typed program come first, so the catalog families
// reuse it. The prompt-render family runs in its own package's binary; see
// promptrender.TestPromptRenderInvariants.
var families = []invariants.Family{
	forbiddencalls.Family,
	specsync.Family,
	sqlschema.Family,
	outbox.Family,
	outbox.RunFamily,
	refusalwrites.Family,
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
