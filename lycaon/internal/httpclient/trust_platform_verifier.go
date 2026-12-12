//go:build darwin || windows

package httpclient

// environmentTrustKeys is empty: the platform verifier ignores trust anchors
// named in the environment.
var environmentTrustKeys []string
