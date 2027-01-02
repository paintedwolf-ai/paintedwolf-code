package invariants_test

import (
	"slices"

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

// nonGoFamilies inspect non-Go repository trees (Den, vendor pins, error
// templates, publication metadata). Running them in their own corpus keeps
// their cached file trees from coexisting with the typed Go program.
var nonGoFamilies = []invariants.Family{
	densource.Family,
	errortext.Family,
	vendorpin.Family,
	publicationFamily,
}

// ssaFamilies share one SSA program built once over the union of packages both
// need, run back-to-back before forbidden-calls loads test-file syntax into the
// corpus, and release the SSA program immediately afterward.
var ssaFamilies = []invariants.Family{
	refusalwrites.Family,
	specsync.Family,
}

// goFamilies run on the Go corpus after the SSA program is released.
// forbidden-calls runs last because its test-file syntax and reference indexes
// are the largest corpus additions after the typed program. The prompt-render
// family runs in its own package's binary; see promptrender.TestPromptRenderInvariants.
var goFamilies = []invariants.Family{
	sqlschema.Family,
	outbox.Family,
	outbox.RunFamily,
	enumclosure.Family,
	closure.Family,
	failclosed.Family,
	untypedboundary.Family,
	vocabsets.Family,
	messageclassifier.Family,
	providerboundary.Family,
	renderedsurface.Family,
	vocabtype.Family,
	catalogload.Family,
	classification.Family,
	forbiddencalls.Family,
}

var families = slices.Concat(nonGoFamilies, ssaFamilies, goFamilies)
