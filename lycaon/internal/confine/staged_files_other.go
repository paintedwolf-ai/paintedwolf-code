//go:build !darwin

package confine

// addStagedFileFloor adds nothing: the boundary here covers paths, not names.
func addStagedFileFloor(*FilesystemRules, []HardDenyWriteSpec, []fsMatch) {}
