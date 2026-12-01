//go:build !darwin || !arm64

package nativegen

func hostMemoryIdentity() (string, string) { return "", "" }
