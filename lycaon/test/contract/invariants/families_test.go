package invariants_test

import (
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogidentity"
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
	"github.com/lycaon/lycaon/test/contract/invariants/renderedsurface"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
	"github.com/lycaon/lycaon/test/contract/invariants/sqlschema"
	"github.com/lycaon/lycaon/test/contract/invariants/storedrecords"
	"github.com/lycaon/lycaon/test/contract/invariants/surfacematrix"
	"github.com/lycaon/lycaon/test/contract/invariants/untypedboundary"
	"github.com/lycaon/lycaon/test/contract/invariants/vendorpin"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabsets"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabtype"
)

// The prompt-render family runs in its own package's binary; see
// promptrender.TestPromptRenderInvariants.
var coreFamilies = []invariants.Family{
	forbiddencalls.Family,
	catalogload.Family,
	specsync.Family,
	sqlschema.Family,
	outbox.Family,
	storedrecords.Family,
	surfacematrix.Family,
	vendorpin.Family,
	enumclosure.Family,
	densource.Family,
	closure.Family,
	failclosed.Family,
	untypedboundary.Family,
	classification.Family,
}

// structuralFamilies registers cross-tree structural invariant families.
// Each family declares its own NeedsTypes flag and plugs in here.
var structuralFamilies = []invariants.Family{
	vocabsets.Family,
	errortext.Family,
	messageclassifier.Family,
	providerboundary.Family,
	renderedsurface.Family,
	vocabtype.Family,
	catalogidentity.Family,
}

var families = slices.Concat(coreFamilies, structuralFamilies)
