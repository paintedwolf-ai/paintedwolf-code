package reviewmint

// Permit is a non-zero capability token minted exclusively under internal/workflow/review
// to authorize reviewdetails.Mint. A zero-value Permit is rejected.
type Permit struct {
	sealed bool
}

// IssuePermit returns a valid non-zero minting permit.
func IssuePermit() Permit {
	return Permit{sealed: true}
}

// Valid reports whether p was issued through IssuePermit rather than a zero literal.
func (p Permit) Valid() bool {
	return p.sealed
}
