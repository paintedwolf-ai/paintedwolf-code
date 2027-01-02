//go:build race

package confine_test

import "os"

// This package tests the helper processes themselves, so they keep the race detector's wait at their
// end and a race of a goroutine that outlives main is still seen.
func init() {
	if err := os.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=1000"); err != nil {
		panic(err)
	}
}
