package lineage

// DescentHidden reports whether the host keeps a live process's descriptors
// from this user, so no walk can say which launch it descends from.
func DescentHidden(pid int) bool {
	err := openDescriptors(pid)
	return err != nil && unreadableByThisUser(pid, err)
}
