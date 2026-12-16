package inject

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// For each declared recipient and an undeclared one: the coordinator receives
// worker words as untrusted data, a worker receives its coordinator's words
// with user authority, and an undeclared recipient gets no parts.
func TestWorkerMessagesPartsFollowRecipient(t *testing.T) {
	block := WorkerMessagesBlock{Header: "header", Messages: "messages"}
	cases := map[WorkerMessageRecipient]struct {
		parts     int
		authority api.ContentAuthority
		trust     api.ContentTrustTier
	}{
		RecipientCoordinator: {2, api.ContentAuthorityNone, api.ContentTrustTierUntrusted},
		RecipientWorker:      {2, api.ContentAuthorityUser, api.ContentTrustTierTrusted},
		"":                   {0, "", ""},
		"undeclared":         {0, "", ""},
	}
	for recipient, want := range cases {
		parts := WorkerMessagesParts(block, recipient)
		if len(parts) != want.parts {
			t.Fatalf("%q: %d parts, want %d", recipient, len(parts), want.parts)
		}
		if want.parts == 0 {
			continue
		}
		data := parts[1]
		if data.Authority != want.authority || data.TrustTier != want.trust {
			t.Fatalf("%q: authority %q trust %q, want %q %q", recipient, data.Authority, data.TrustTier, want.authority, want.trust)
		}
	}
}
