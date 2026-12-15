//go:build (!darwin && !linux) || (darwin && !cgo)

package systemproxy

// current reports no system proxy configuration.
func current() (Configuration, error) { return Configuration{Source: SourceNone, Mode: ModeNone}, nil }
