//go:build !darwin

package confine

func isControlPlaneRawDisk(string) bool { return false }

func (*ActionLease) bindOwnSockets(*Confinement) {}
