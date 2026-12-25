// Package fssync centralizes durable write flushing to stable storage.
package fssync

import "os"

// File flushes f to stable storage.
func File(f *os.File) error {
	return flush(f)
}

// Drive hands f to its drive, which may still cache it. Many files become stable
// with one later File on the same volume, at the cost of a single drive flush.
func Drive(f *os.File) error {
	return handOver(f)
}
