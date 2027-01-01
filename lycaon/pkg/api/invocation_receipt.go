package api

// WasInvoked reports whether the tool is known to have run.
func (r InvocationReceipt) WasInvoked() bool {
	return r.Invoked != nil && *r.Invoked
}

// NotInvoked reports whether the tool is known not to have run.
func (r InvocationReceipt) NotInvoked() bool {
	return r.Invoked != nil && !*r.Invoked
}
