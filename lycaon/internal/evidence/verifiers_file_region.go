package evidence

import (
	"strings"
)

type fileRegionVerifier struct{}

func (fileRegionVerifier) Verify(rec Record, claim Claim) (bool, string) {
	return VerifyFileRegion(rec, claim)
}

// VerifyFileRegion checks a path/line/excerpt claim against a read-shaped record.
func VerifyFileRegion(rec Record, claim Claim) (bool, string) {
	if rec.SourceDelivery != nil {
		return verifyDeliveredSource(rec, claim)
	}
	excerpt := strings.TrimSpace(claim.Excerpt)
	_, observed := claimedPath(rec, claim.Path)
	pathHolds := observed || (rec.Path == "" && claim.Path == "")

	if claim.Line <= 0 && excerpt == "" {
		return pathHolds, ""
	}

	if claim.Line <= 0 && excerpt != "" {
		rec.Body, _ = providerExcerptBodies(rec)
		if excerptInRecordBodies(rec, excerpt) {
			return true, ""
		}
		return false, ""
	}

	if excerpt != "" {
		if excerptAtCitedLine(rec, claim.Path, claim.Line, excerpt, EvidenceLineBindWindow) {
			return true, ""
		}
		if rec.Survey {
			var sourceVersion bool
			rec.Body, sourceVersion = providerExcerptBodies(rec)
			if !sourceVersion && excerptInRecordBodies(rec, excerpt) {
				return true, ""
			}
		}
		return false, ""
	}

	return pathHolds, ""
}

// pathObservedInRecord reports whether rec observed the file a ledger key names.
func pathObservedInRecord(rec Record, path string) bool {
	_, ok := rec.storedPath(path)
	return ok
}
