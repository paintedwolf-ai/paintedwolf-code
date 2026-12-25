package api

// InvocationInvokedPtr returns a pointer to v for InvocationReceipt.Invoked.
func InvocationInvokedPtr(v bool) *bool { return &v }

// WasInvoked reports whether the receipt records that the tool ran.
func (r InvocationReceipt) WasInvoked() bool {
	return r.Invoked != nil && *r.Invoked
}

// NotInvoked reports whether the receipt records that the tool did not run.
func (r InvocationReceipt) NotInvoked() bool {
	return r.Invoked != nil && !*r.Invoked
}

// InvokedUnknown reports whether the tool started before interruption so
// whether it ran is unknown.
func (r InvocationReceipt) InvokedUnknown() bool {
	return r.Invoked == nil
}
