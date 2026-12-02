//go:build !darwin

package confine

func (l *ActionLease) bindOwnSockets(*Confinement) {}
