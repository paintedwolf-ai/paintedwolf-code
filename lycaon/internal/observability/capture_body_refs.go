package observability

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// bodyRefRunes is the shortest body worth replacing with a reference. Below it
// the reference costs more than the text it saves.
const bodyRefRunes = 512

// maxBodyRefs bounds the digests one capture log remembers.
const maxBodyRefs = 4096

// bodyRefs tracks long bodies already written to the current capture log, along
// with the 1-based part number where each body first appeared.
// Callers synchronize access under the owning log's lock.
type bodyRefs struct {
	limit int
	seen  map[string]int
	// order tracks insertion so the oldest digest is evicted first.
	order []string
}

func newBodyRefs(limit int) *bodyRefs {
	if limit <= 0 {
		limit = maxBodyRefs
	}
	return &bodyRefs{
		limit: limit,
		seen:  make(map[string]int),
	}
}

func (b *bodyRefs) clear() {
	b.seen = make(map[string]int)
	b.order = nil
}

// stagedBodyRefs holds provisional digest claims for one record until its write succeeds.
type stagedBodyRefs struct {
	base        *bodyRefs
	currentPart int
	seen        map[string]int
	order       []string
}

func (b *bodyRefs) stage(part int) *stagedBodyRefs {
	if part <= 0 {
		part = 1
	}
	return &stagedBodyRefs{base: b, currentPart: part}
}

// claim records a provisional digest and reports the part where it first
// appeared along with whether this is its first sighting.
func (s *stagedBodyRefs) claim(digest string) (firstPart int, isFirst bool) {
	if s.base != nil {
		if part, ok := s.base.seen[digest]; ok {
			return part, false
		}
	}
	if part, ok := s.seen[digest]; ok {
		return part, false
	}
	if s.seen == nil {
		s.seen = make(map[string]int)
	}
	part := s.currentPart
	if part <= 0 {
		part = 1
	}
	s.seen[digest] = part
	s.order = append(s.order, digest)
	return part, true
}

// commit merges provisional claims into the base set, evicting oldest entries past its bound.
func (s *stagedBodyRefs) commit() {
	if s.base == nil || len(s.order) == 0 {
		return
	}
	for _, digest := range s.order {
		if _, ok := s.base.seen[digest]; ok {
			continue
		}
		if len(s.base.order) >= s.base.limit {
			delete(s.base.seen, s.base.order[0])
			s.base.order = s.base.order[1:]
		}
		s.base.seen[digest] = s.seen[digest]
		s.base.order = append(s.base.order, digest)
	}
	s.seen = nil
	s.order = nil
}

func bodyDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

type captureBodyDedupScreen struct {
	refs *stagedBodyRefs
}

func (s captureBodyDedupScreen) Text(path, _ string, value string) string {
	if strings.HasSuffix(path, ".key") ||
		path == "source_context" ||
		strings.HasPrefix(path, "source_context.") {
		return value
	}
	return s.refs.referenceOrBody(value)
}

func (captureBodyDedupScreen) Whole(_ string, _ []string) bool {
	return false
}

// dedupeMessageBodies returns a copy of msgs with every repeated, already-redacted
// long string body (content, content_parts, tool_calls, tool_result, file edits,
// and other structured fields) replaced by digest references against refs.
func dedupeMessageBodies(msgs []api.Message, refs *stagedBodyRefs) []api.Message {
	if len(msgs) == 0 {
		return msgs
	}
	screen := captureBodyDedupScreen{refs: refs}
	out := make([]api.Message, len(msgs))
	for i, msg := range msgs {
		out[i] = api.MapText(msg, "", screen)
	}
	return out
}

// dedupeToolCaptures replaces repeated long tool descriptions and schema strings
// with digest references against refs.
func dedupeToolCaptures(tools []LLMToolCapture, refs *stagedBodyRefs) []LLMToolCapture {
	if len(tools) == 0 {
		return tools
	}
	return api.MapText(tools, "tools", captureBodyDedupScreen{refs: refs})
}

func (s *stagedBodyRefs) referenceOrBody(content string) string {
	if len([]rune(content)) < bodyRefRunes {
		return content
	}
	digest := bodyDigest(content)
	firstPart, isFirst := s.claim(digest)
	if isFirst {
		return content + "\n[capture-body " + digest + "]"
	}
	if firstPart == s.currentPart || firstPart <= 0 {
		return "[capture-body " + digest + " — identical to its first appearance in this file]"
	}
	return fmt.Sprintf("[capture-body %s — identical to its first appearance in part %d]", digest, firstPart)
}
