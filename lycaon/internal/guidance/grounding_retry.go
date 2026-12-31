package guidance

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
)

// offenderIdentityKeyField carries a digest of the full offender list, so
// stuck-loop detection distinguishes changes beyond the display sample cap
// while the refusal data stays bounded.
const offenderIdentityKeyField = "offenders_identity_key"

func offenderIdentityKey(offenders []string) string {
	if len(offenders) == 0 {
		return ""
	}
	sum := sha256.New()
	for _, tok := range offenders {
		tok = strings.TrimSpace(tok)
		_, _ = fmt.Fprintf(sum, "%d:%s;", len(tok), tok)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// GroundingOffenderKey fingerprints a grounding reject for stuck-loop detection.
// Citations-required keys are Code-only: the offender count drifts as the ledger grows.
func GroundingOffenderKey(code string, data map[string]any) string {
	code = strings.TrimSpace(code)
	if CitationsRequiredFamily(code) {
		return code
	}
	if data == nil {
		return code
	}
	// A repair's own target IDs change between attempts; its values do not.
	if key, ok := data[citationRepairKeyField].(string); ok {
		return code + ":" + key
	}
	sample, _ := data["offenders_sample"].(string)
	if key, ok := data[offenderIdentityKeyField].(string); ok && key != "" {
		return code + ":" + sample + ":" + key
	}
	count := data["offender_count"]
	return fmt.Sprintf("%s:%v:%s", code, count, sample)
}

// CitationsRequiredFamily identifies missing typed references when the ledger
// contains observations. Its offender key stays Code-only.
func CitationsRequiredFamily(code string) bool {
	return hintregistry.InFamily(code, hintregistry.FamilyCitationsRequired)
}

// GroundingRetryBypassesStuckDetection reports codes where the model can fix the
// offender by fetching or searching the URL, or adjusting its report document fence,
// so repeating the same unread member or URL must not exhaust the retry budget early.
func GroundingRetryBypassesStuckDetection(code string) bool {
	switch strings.TrimSpace(code) {
	case policycode.InvestUrlNotObserved.String(), policycode.SynthUrlNotObserved.String(), policycode.WorkerUrlNotObserved.String():
		return true
	default:
		return hintregistry.InFamily(code, hintregistry.FamilyReportDocument)
	}
}
