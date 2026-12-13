package prompts

import (
	"fmt"
	"slices"
	"strings"
)

// ReaderHostConsumer structurally declares a compiled Go host projection that
// directly consumes one or more typed Reader scalar facts outside pongo templates.
// Contract tests inspect this registration and exercise Project against
// independent fixtures to prove live consumption; it also provides structured
// host-consumer metadata ready for future HF04 reference generation.
type ReaderHostConsumer struct {
	Symbol      string
	Adapter     string
	Facts       []string
	Description string
	Project     func(Reader) any
}

func validateReaderHostConsumers(vocab ReaderFactVocabulary, raw []ReaderHostConsumer) ([]ReaderHostConsumer, map[string][]ReaderHostConsumer, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	seenSym := make(map[string]bool, len(raw))
	out := make([]ReaderHostConsumer, 0, len(raw))
	byScalar := make(map[string][]ReaderHostConsumer)
	for _, c := range raw {
		sym := strings.TrimSpace(c.Symbol)
		if sym == "" {
			return nil, nil, fmt.Errorf("reader host consumer: symbol is required")
		}
		if seenSym[sym] {
			return nil, nil, fmt.Errorf("reader host consumer %s: duplicate consumer symbol", sym)
		}
		if c.Project == nil {
			return nil, nil, fmt.Errorf("reader host consumer %s: project function is required", sym)
		}
		if len(c.Facts) == 0 {
			return nil, nil, fmt.Errorf("reader host consumer %s: at least one declared scalar fact is required", sym)
		}
		seenFact := make(map[string]bool, len(c.Facts))
		facts := make([]string, 0, len(c.Facts))
		for _, f := range c.Facts {
			name := strings.TrimSpace(f)
			if _, ok := vocab.Scalars[name]; !ok {
				return nil, nil, fmt.Errorf("reader host consumer %s: undeclared scalar fact %q", sym, f)
			}
			if !seenFact[name] {
				seenFact[name] = true
				facts = append(facts, name)
			}
		}
		normalized := ReaderHostConsumer{
			Symbol:      sym,
			Adapter:     strings.TrimSpace(c.Adapter),
			Facts:       facts,
			Description: strings.TrimSpace(c.Description),
			Project:     c.Project,
		}
		seenSym[sym] = true
		out = append(out, normalized)
		for _, name := range facts {
			byScalar[name] = append(byScalar[name], normalized)
		}
	}
	return out, byScalar, nil
}

// HostConsumers returns a copy of all structurally declared Go host consumers.
func (s *ReaderBindingSet) HostConsumers() []ReaderHostConsumer {
	if s == nil || len(s.hostConsumers) == 0 {
		return nil
	}
	out := make([]ReaderHostConsumer, len(s.hostConsumers))
	for i, c := range s.hostConsumers {
		c.Facts = slices.Clone(c.Facts)
		out[i] = c
	}
	return out
}

// HostConsumersForScalar returns the structurally declared Go host consumers
// that read scalar name.
func (s *ReaderBindingSet) HostConsumersForScalar(name string) []ReaderHostConsumer {
	if s == nil {
		return nil
	}
	list := s.hostConsumersByFact[name]
	if len(list) == 0 {
		return nil
	}
	out := make([]ReaderHostConsumer, len(list))
	for i, c := range list {
		c.Facts = slices.Clone(c.Facts)
		out[i] = c
	}
	return out
}
