package secretcap

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// resolveReference is the text in the place of one reference and the secrets
// it is made from. The caller holds r.mu.
func (s *Service) resolveReference(ctx context.Context, id string, access ResolveContext, r *Resolution) (string, []string, error) {
	if access.Derived != nil {
		if derived, ok := access.Derived(id); ok {
			return s.derive(ctx, id, derived, access, r)
		}
	}
	secret, ok := r.values[id]
	if !ok {
		if len(r.values) >= maxReferencesPerCall {
			return "", nil, &ReferenceLimitError{Count: len(r.values) + 1, Limit: maxReferencesPerCall}
		}
		var err error
		secret, err = s.substitute(ctx, id, access)
		if err != nil {
			return "", nil, err
		}
		secret.useID = s.repository.recordUse(ctx, id, secret.version, UseResolved, access)
		r.values[id] = secret
	}
	return secret.value, []string{id}, nil
}

func (s *Service) derive(ctx context.Context, id string, derived secretmatch.DerivedText, access ResolveContext, r *Resolution) (string, []string, error) {
	var source strings.Builder
	var ids []string
	end := 0
	for _, match := range secretmatch.ReferenceTokenIndexes(derived.Source) {
		value, from, err := s.resolveReference(ctx, derived.Source[match[2]:match[3]], access, r)
		if err != nil {
			return "", nil, err
		}
		source.WriteString(derived.Source[end:match[0]])
		source.WriteString(value)
		ids, end = append(ids, from...), match[1]
	}
	source.WriteString(derived.Source[end:])
	text, err := derived.Make(source.String())
	if err != nil {
		return "", nil, err
	}
	if r.derived == nil {
		r.derived, r.madeFrom = map[string]string{}, map[secretmatch.SecretFingerprint][]string{}
	}
	r.derived[id] = text
	if s.fingerprint != nil {
		r.madeFrom[s.fingerprint(text)] = ids
	}
	for _, secret := range ids {
		// Every screen of the chat knows the text as this secret's.
		s.repository.rememberValue(access.ChatSessionID, r.values[secret].name, secret, text)
		r.NoteEncoding(secret, text)
	}
	return text, ids, nil
}
