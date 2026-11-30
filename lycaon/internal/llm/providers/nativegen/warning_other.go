//go:build !darwin || !arm64

package nativegen

func hostMemoryEnvelopes(RuntimeConfig) []memoryEnvelope { return nil }
