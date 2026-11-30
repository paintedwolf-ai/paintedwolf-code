//go:build !darwin || !arm64

package nativegen

func hostWarningEnvelopes(RuntimeConfig) []warningEnvelope { return nil }
