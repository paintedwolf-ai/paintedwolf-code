//go:build !linux

package configlayout

import "context"

type nixRetentionState struct{}

// RetainRunningNix has no roots to register on other operating systems.
func RetainRunningNix(context.Context) (*NixRetention, error) { return &NixRetention{}, nil }
