package observability

import (
	"crypto/sha256"
	"encoding/base64"

	"github.com/lycaon/lycaon/pkg/api"
)

// bodyRefRunes is the shortest body worth replacing with a reference. Below it
// the reference costs more than the text it saves.
const bodyRefRunes = 512

// maxBodyRefs bounds the digests one capture file remembers.
const maxBodyRefs = 4096

// bodyRefs tracks long bodies already written to the current capture file.
// Callers synchronize access under the owning log's lock.
type bodyRefs struct {
	limit int
	seen  map[string]struct{}
	// order tracks insertion so the oldest digest is evicted first.
	order []string
}

func newBodyRefs(limit int) *bodyRefs {
	if limit <= 0 {
		limit = maxBodyRefs
	}
	return &bodyRefs{
		limit: limit,
		seen:  make(map[string]struct{}),
	}
}

func (b *bodyRefs) clear() {
	b.seen = make(map[string]struct{})
	b.order = nil
}

// stagedBodyRefs holds provisional digest claims for one record until its write succeeds.
type stagedBodyRefs struct {
	base  *bodyRefs
	seen  map[string]struct{}
	order []string
}

func (b *bodyRefs) stage() *stagedBodyRefs {
	return &stagedBodyRefs{base: b}
}

// claim records a provisional digest and reports whether this is its first sighting.
func (s *stagedBodyRefs) claim(digest string) bool {
	if s.base != nil {
		if _, ok := s.base.seen[digest]; ok {
			return false
		}
	}
	if _, ok := s.seen[digest]; ok {
		return false
	}
	if s.seen == nil {
		s.seen = make(map[string]struct{})
	}
	s.seen[digest] = struct{}{}
	s.order = append(s.order, digest)
	return true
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
		s.base.seen[digest] = struct{}{}
		s.base.order = append(s.base.order, digest)
	}
	s.seen = nil
	s.order = nil
}

func bodyDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

// dedupeMessageBodies returns a copy of msgs with repeated, already-redacted
// bodies replaced by digest references against refs.
func dedupeMessageBodies(msgs []api.Message, refs *stagedBodyRefs) []api.Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]api.Message, len(msgs))
	for i, msg := range msgs {
		msg.Content = refs.referenceOrBody(msg.Content)
		if msg.ToolResult != nil {
			clone := *msg.ToolResult
			clone.Content = refs.referenceOrBody(clone.Content)
			msg.ToolResult = &clone
		}
		out[i] = msg
	}
	return out
}

func (s *stagedBodyRefs) referenceOrBody(content string) string {
	if len([]rune(content)) < bodyRefRunes {
		return content
	}
	digest := bodyDigest(content)
	if s.claim(digest) {
		return content + "\n[capture-body " + digest + "]"
	}
	return "[capture-body " + digest + " — identical to its first appearance in this file]"
}
