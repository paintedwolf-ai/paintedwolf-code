//go:build !linux

package fspath

// PersonalFolders is empty: the folders have the same names for everyone here.
func PersonalFolders(string) map[string]string { return nil }
