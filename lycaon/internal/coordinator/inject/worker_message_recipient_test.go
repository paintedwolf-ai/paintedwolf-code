package inject

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// The host's framing carries system authority and the coordinator's words
// carry user authority, so a worker follows them without taking them for the host's.
func TestWorkerMessagesPartsKeepEachAuthority(t *testing.T) {
	parts := WorkerMessagesParts(WorkerMessagesBlock{Header: "header", Messages: "messages"})
	if len(parts) != 2 || parts[0].Authority != api.ContentAuthoritySystem || parts[0].Origin != api.MessageOriginHost ||
		parts[1].Authority != api.ContentAuthorityUser || parts[1].Origin != api.MessageOriginPeerAgent {
		t.Fatalf("parts = %+v", parts)
	}
	if parts := WorkerMessagesParts(WorkerMessagesBlock{}); parts != nil {
		t.Fatalf("empty block has parts %+v", parts)
	}
}
