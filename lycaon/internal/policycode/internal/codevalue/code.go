// Package codevalue gates policy code construction: only the policycode tree
// can name a Key, so only it calls policycode.New.
package codevalue

// Key admits constructing a declared policy code.
type Key struct{}
