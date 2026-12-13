package promptcachesim

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/tokenest"
)

const (
	// UnitTokens marks counts produced by a declared tokenizer or exact fixture counter.
	UnitTokens = "tokens"
	// UnitEstimatedTokens marks counts produced by a byte/char proxy when no tokenizer is declared.
	UnitEstimatedTokens = "estimated_tokens"
	// ProxyBytesDiv4Identity identifies the explicit 4-bytes-per-estimated-token proxy.
	ProxyBytesDiv4Identity = "proxy:bytes_div_4"
)

// UnitCounter measures text while carrying explicit counter identity and unit.
// Raw byte lengths are never compared directly against token ceilings.
type UnitCounter struct {
	Identity string
	Unit     string
	countFn  func(string) (int, error)
}

// CounterForModel resolves the declared model tokenizer via modelinfo and
// tokenest, falling back to the labeled bytes/4 proxy for unknown tokenizers.
func CounterForModel(model string) (UnitCounter, error) {
	encoding := modelinfo.DefaultModelContextWindows().TextEncoding(model)
	if encoding == "" {
		return NewProxyCounter(), nil
	}
	counter, err := tokenest.NewCounter(encoding)
	if err != nil {
		return UnitCounter{}, fmt.Errorf("counter for model %q (%s): %w", model, encoding, err)
	}
	return UnitCounter{
		Identity: "tiktoken:" + counter.Method(),
		Unit:     UnitTokens,
		countFn:  counter.Count,
	}, nil
}

// NewProxyCounter returns the explicitly labeled bytes-to-estimated-token proxy.
func NewProxyCounter() UnitCounter {
	return UnitCounter{
		Identity: ProxyBytesDiv4Identity,
		Unit:     UnitEstimatedTokens,
		countFn: func(text string) (int, error) {
			return tokenest.FromUnitCount(len(text), tokenest.DefaultDivisor), nil
		},
	}
}

// NewFixtureCounter returns a deterministic counter for hand-calculated
// calibration tests.
func NewFixtureCounter(identity string, fn func(string) int) UnitCounter {
	if identity == "" {
		identity = "fixture:exact"
	}
	return UnitCounter{
		Identity: identity,
		Unit:     UnitTokens,
		countFn: func(text string) (int, error) {
			if fn == nil {
				return 0, nil
			}
			return fn(text), nil
		},
	}
}

// Count returns the measured units for text.
func (c UnitCounter) Count(text string) (int, error) {
	if c.countFn == nil {
		return 0, fmt.Errorf("promptcachesim: uninitialized UnitCounter %q", c.Identity)
	}
	return c.countFn(text)
}

// IsEstimate reports whether counts are estimated rather than tokenized.
func (c UnitCounter) IsEstimate() bool {
	return c.Unit == UnitEstimatedTokens
}
