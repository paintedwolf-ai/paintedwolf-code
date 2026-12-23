// Package errornode distinguishes a direct failure from evidence belonging
// to another step in an error chain.
package errornode

// Direct returns the exact error pointer stored in node, or nil. A joined
// or wrapped child cannot establish a fact about its parent. Do not invoke
// user-defined As, Is or Unwrap methods, or compare arbitrary dynamic values.
func Direct[P interface {
	*T
	error
}, T any](node any) P {
	direct, _ := node.(P)
	return direct
}
