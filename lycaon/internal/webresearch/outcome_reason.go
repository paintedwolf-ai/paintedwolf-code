package webresearch

// OutcomeReason says why a provider produced no usable hits, or "ok". A
// provider error state is also an outcome reason.
type OutcomeReason string

const (
	ReasonOK                    OutcomeReason = "ok"
	ReasonTimeout               OutcomeReason = "timeout"
	ReasonCut                   OutcomeReason = "cut"
	ReasonParseError            OutcomeReason = "parse_error"
	ReasonSearchError           OutcomeReason = "search_error"
	ReasonAuthMissing           OutcomeReason = "auth_missing"
	ReasonNotConfigured         OutcomeReason = "not_configured"
	ReasonDiscovererUnavailable OutcomeReason = "discoverer_unavailable"
	ReasonNoProvidersEnabled    OutcomeReason = "no_providers_enabled"
	ReasonFetchFailed           OutcomeReason = "fetch_failed"
	ReasonNoResults             OutcomeReason = "no_results"
	ReasonPaced                 OutcomeReason = "paced"
	ReasonDown                  OutcomeReason = "down"
)

// reasonClass is how an outcome reason bears on a search and on provider health.
type reasonClass int

const (
	// reasonNeutral neither fails the search nor affects provider health.
	reasonNeutral reasonClass = iota + 1
	// reasonSoftSkip is a provider that did not run or found nothing.
	reasonSoftSkip
	// reasonHardFailure counts against provider health.
	reasonHardFailure
)

// outcomeReasonClasses classifies every declared reason. Rejections, limits,
// pacing and cancellation do not affect health.
var outcomeReasonClasses = map[OutcomeReason]reasonClass{
	ReasonOK:                               reasonNeutral,
	ReasonSearchError:                      reasonNeutral,
	OutcomeReason(ErrorCredentialRejected): reasonNeutral,
	OutcomeReason(ErrorQuotaExhausted):     reasonNeutral,
	OutcomeReason(ErrorRateLimited):        reasonNeutral,
	OutcomeReason(ErrorRequestRejected):    reasonNeutral,
	ReasonAuthMissing:                      reasonSoftSkip,
	ReasonNotConfigured:                    reasonSoftSkip,
	ReasonDiscovererUnavailable:            reasonSoftSkip,
	ReasonNoProvidersEnabled:               reasonSoftSkip,
	ReasonFetchFailed:                      reasonSoftSkip,
	ReasonNoResults:                        reasonSoftSkip,
	ReasonPaced:                            reasonSoftSkip,
	ReasonDown:                             reasonSoftSkip,
	ReasonCut:                              reasonSoftSkip,
	ReasonTimeout:                          reasonHardFailure,
	ReasonParseError:                       reasonHardFailure,
	OutcomeReason(ErrorUnavailable):        reasonHardFailure,
}

// hardFailure reports a reason that counts against provider health. An
// undeclared reason does, so it is never mistaken for a healthy skip.
func (r OutcomeReason) hardFailure() bool {
	class, ok := outcomeReasonClasses[r]
	return !ok || class == reasonHardFailure
}

// softSkip reports a provider that did not run or found nothing, as opposed to
// one that failed. An undeclared reason is a failure.
func (r OutcomeReason) softSkip() bool {
	return outcomeReasonClasses[r] == reasonSoftSkip
}
