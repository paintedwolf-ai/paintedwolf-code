package llm

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// RetiredConfigKey is a key a released device providers file may carry that
// the host no longer applies. Path segments are YAML keys; [] matches every
// sequence item and {} every map value.
type RetiredConfigKey struct {
	Path        string
	LastRelease string
	// Successor names what replaced the key; empty when the key never took
	// effect and nothing replaces it.
	Successor string
}

// RetiredKeyNotice reports one retired key found in a device providers file.
type RetiredKeyNotice struct {
	Key RetiredConfigKey
	// Location is the key's concrete path in the file.
	Location string
}

// retiredProviderConfigKeys is every key a released device providers file
// could carry that this build accepts and ignores. Append; never remove.
var retiredProviderConfigKeys = func() []RetiredConfigKey {
	const lastRelease = "v1.0.3-rc1"
	keys := []RetiredConfigKey{
		{Path: "provider_capacity.hold", LastRelease: lastRelease, Successor: "provider_capacity.retry"},
		{Path: "model_prompt_cache.[].request_marker", LastRelease: lastRelease},
	}
	for _, retry := range []string{"providers.[].http_retry", "http_retry_profiles.{}.http_retry"} {
		for _, key := range []string{"max_retries", "max_wait_ms", "backoff_ms"} {
			keys = append(keys, RetiredConfigKey{Path: retry + ".capacity." + key, LastRelease: lastRelease, Successor: "provider_capacity.retry"})
		}
		// Released decoders accepted these nested blocks, but validation
		// refused them wherever they applied.
		for _, key := range []string{"capacity", "rate_limit", "transport", "availability"} {
			keys = append(keys, RetiredConfigKey{Path: retry + ".capacity." + key, LastRelease: lastRelease})
		}
	}
	return keys
}()

// stripRetiredKeys removes every retired key from a device providers
// document and reports each one it removed.
func stripRetiredKeys(doc *yaml.Node, keys []RetiredConfigKey) []RetiredKeyNotice {
	if doc == nil || len(doc.Content) == 0 {
		return nil
	}
	var notices []RetiredKeyNotice
	for _, key := range keys {
		segments := strings.Split(key.Path, ".")
		stripPath(doc.Content[0], segments, "", func(location string) {
			notices = append(notices, RetiredKeyNotice{Key: key, Location: location})
		})
	}
	return notices
}

func stripPath(node *yaml.Node, segments []string, at string, found func(string)) {
	if node == nil || len(segments) == 0 {
		return
	}
	segment, rest := segments[0], segments[1:]
	switch {
	case segment == "[]" && node.Kind == yaml.SequenceNode:
		for i, item := range node.Content {
			stripPath(item, rest, fmt.Sprintf("%s[%d]", at, i), found)
		}
	case node.Kind != yaml.MappingNode || segment == "[]":
	case segment == "{}":
		for i := 0; i+1 < len(node.Content); i += 2 {
			stripPath(node.Content[i+1], rest, joinKey(at, node.Content[i].Value), found)
		}
	default:
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Value != segment {
				continue
			}
			location := joinKey(at, segment)
			if len(rest) == 0 {
				node.Content = append(node.Content[:i], node.Content[i+2:]...)
				found(location)
				return
			}
			stripPath(node.Content[i+1], rest, location, found)
			return
		}
	}
}

func joinKey(at, key string) string {
	if at == "" {
		return key
	}
	return at + "." + key
}
