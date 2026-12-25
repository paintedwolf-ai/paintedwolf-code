// Package hosttest names destinations in tests.
package hosttest

import "github.com/lycaon/lycaon/internal/hostscope"

// Host parses name and panics on text that names no host.
func Host(name string) hostscope.Host {
	host, err := hostscope.ParseHost(name)
	if err != nil {
		panic(err)
	}
	return host
}
