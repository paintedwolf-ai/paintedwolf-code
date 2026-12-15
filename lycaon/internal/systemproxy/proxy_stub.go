//go:build (!darwin && !linux) || (darwin && !cgo)

package systemproxy

// Current reports no system proxy configuration.
func Current() (Configuration, error) { return Configuration{Source: SourceNone, Mode: ModeNone}, nil }
