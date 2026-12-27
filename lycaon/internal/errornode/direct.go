// Package errornode distinguishes a direct failure from evidence belonging
// to another step in an error chain.
package errornode

import "reflect"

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

// Same matches a bare sentinel, including value errors such as syscall.Errno.
// A failure joined with a sentinel still needs its own handling.
func Same(node, sentinel error) bool {
	target := reflect.ValueOf(sentinel)
	return target.Comparable() && target.Equal(reflect.ValueOf(node))
}
