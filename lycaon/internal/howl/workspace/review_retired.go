package workspace

import "fmt"

// RootAuthority names what a write approval was given for: one naming of a
// root, its folder and the caller. The registry advances the epoch when a root
// is renamed or moved, and never reuses one.
type RootAuthority struct {
	Epoch       uint64
	Path, Actor string
}

func (a RootAuthority) String() string {
	return fmt.Sprintf("%d/%q/%q", a.Epoch, a.Path, a.Actor)
}
