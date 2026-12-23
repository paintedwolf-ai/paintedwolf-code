package hostmarker

// CompareLabels assigns one response label to each compared artifact in
// request order. A client receiving an older request without explicit options
// needs the same answers the host will accept.
func CompareLabels() []string {
	return []string{"A", "B", "C", "D"}
}

// WorkerSummaryLabels separates the claims, checks and unfinished work of a
// settled worker round. These labels delimit blocks in persisted summary text.
func WorkerSummaryLabels() []string {
	return []string{"Contribution", "Verification", "Remaining"}
}
