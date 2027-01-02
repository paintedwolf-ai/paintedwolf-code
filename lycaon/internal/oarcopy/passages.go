package oarcopy

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/oarcore"
	"gopkg.in/yaml.v3"
)

// Passages holds copy that several policies show, each under the fact that
// binds it. Only copy may bind them, as with the words of a reason.
type Passages map[string]string

// ParsePassages refuses a passage that has no fact or cannot render.
func ParsePassages(data []byte) (Passages, error) {
	var out Passages
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("policy passages: %w", err)
	}
	for _, fact := range slices.Sorted(maps.Keys(out)) {
		if !strings.HasPrefix(fact, HostFactNamespace+".") || strings.TrimSpace(out[fact]) == "" {
			return nil, fmt.Errorf("policy passages: %q needs a host fact and words", fact)
		}
		if _, err := oarcore.ParseCopy(out[fact]); err != nil {
			return nil, fmt.Errorf("policy passages: %s: %w", fact, err)
		}
	}
	return out, nil
}

// References lists the facts a passage reads. Another fact has none.
func (p Passages) References(fact string) []string {
	refs := map[string]bool{}
	bindings, _ := oarcore.ParseCopy(p[fact])
	for _, binding := range bindings {
		refs[binding.Name] = true
	}
	return slices.Sorted(maps.Keys(refs))
}

var cachedPassages struct {
	sync.Mutex
	loaded     bool
	generation uint64
	value      Passages
	err        error
}

// LoadPassages reads the pack once per immutable configuration source.
func LoadPassages() (Passages, error) {
	if !config.SourceImmutable() {
		data, err := config.Read(config.PolicyPassages)
		if err != nil {
			return nil, err
		}
		return ParsePassages(data)
	}
	generation := config.SourceGeneration()
	cachedPassages.Lock()
	defer cachedPassages.Unlock()
	if !cachedPassages.loaded || cachedPassages.generation != generation {
		data, err := config.Read(config.PolicyPassages)
		var value Passages
		if err == nil {
			value, err = ParsePassages(data)
		}
		if err != nil {
			value = nil
		}
		cachedPassages.value, cachedPassages.err, cachedPassages.generation, cachedPassages.loaded = value, err, generation, true
	}
	return cachedPassages.value, cachedPassages.err
}
