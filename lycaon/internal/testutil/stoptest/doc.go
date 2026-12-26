// Package stoptest checks what is left of an operation that the end of the process cuts short.
//
// The steps are the operation's own: every call that changes a file, seen at the system boundary.
// It runs on Linux on amd64; other systems have no test file for it.
package stoptest
