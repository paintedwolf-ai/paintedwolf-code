package gates

// HumanApproval is where a phase's approval stands for its blueprint as it is
// now. The zero value is a phase that asks for no approval.
type HumanApproval struct {
	// Content is the blueprint the other fields were evaluated on.
	Content string
	// Ready reports that the blueprint can be approved.
	Ready bool
	// Approved reports that a person approved this content.
	Approved bool
	// Missing names what the blueprint still needs before it can be approved.
	Missing []string
}

// Awaiting reports whether only a person's approval is outstanding.
func (a HumanApproval) Awaiting() bool { return a.Ready && !a.Approved }
