package llm

import (
	"context"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

// secretReplacements is what the host wrote into one request copy, by kind.
type secretReplacements struct {
	redactions, references int
}

func (r *secretReplacements) add(kind api.RedactionKind) {
	if kind == api.RedactionKindManagedReference {
		r.references++
		return
	}
	r.redactions++
}

func (r *secretReplacements) addMeta(meta *api.HostSecretRedactionMeta) {
	r.redactions += meta.Redactions()
	r.references += meta.References()
}

func (r secretReplacements) empty() bool { return r.redactions == 0 && r.references == 0 }

// HostSecretRedactionNotice describes replacements selected by span metadata.
func HostSecretRedactionNotice(ctx context.Context, redactions, references bool) string {
	if !redactions && !references {
		return ""
	}
	return guidance.SecretReplacementNotice(ctx, redactions, references)
}

// AppendHostSecretRedactionNotice adds one notice for the replacements in messages.
func AppendHostSecretRedactionNotice(ctx context.Context, messages []api.Message) []api.Message {
	return appendHostSecretRedactionNotice(ctx, messages, secretReplacements{})
}

// appendHostSecretRedactionNotice also counts tool-definition replacements. An
// existing notice is rewritten in place, since a later screen may add a kind.
func appendHostSecretRedactionNotice(ctx context.Context, messages []api.Message, definitions secretReplacements) []api.Message {
	written := definitions
	existing := -1
	for i, msg := range messages {
		if msg.Kind == api.MessageKindHostSecretRedactionNotice {
			existing = i
			continue
		}
		written.addMeta(msg.HostSecretRedaction)
	}
	if written.empty() {
		return messages
	}
	content := HostSecretRedactionNotice(ctx, written.redactions > 0, written.references > 0)
	if existing >= 0 {
		if messages[existing].Content == content {
			return messages
		}
		out := append([]api.Message(nil), messages...)
		out[existing].Content = content
		return out
	}
	return append(append([]api.Message(nil), messages...), api.Message{
		Role:      api.MessageRoleSystem,
		Kind:      api.MessageKindHostSecretRedactionNotice,
		Content:   content,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem,
		TrustTier: api.ContentTrustTierTrusted,
	})
}
