package data

import "sync"

var (
	tokensOnce             sync.Once
	tokensLogProbabilities map[string]map[string]float64
)

// TokensLogProbabilities builds its table at the first call. It has 240,000
// lines, and most processes that link this package classify nothing.
func TokensLogProbabilities() map[string]map[string]float64 {
	tokensOnce.Do(func() { tokensLogProbabilities = newTokensLogProbabilities() })
	return tokensLogProbabilities
}
