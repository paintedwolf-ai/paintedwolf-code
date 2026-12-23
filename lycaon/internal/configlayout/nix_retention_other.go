//go:build !linux

package configlayout

import "context"

// NixRetention is one live indirect root. A desktop can independently hold a
// shared lock on LockPath so a dead helper cannot make its root reclaimable.
type NixRetention struct {
	LockPath string
	release  func()
}

// RetainRunningNix has no roots to register on other operating systems.
func RetainRunningNix(context.Context) (*NixRetention, error) { return &NixRetention{}, nil }
