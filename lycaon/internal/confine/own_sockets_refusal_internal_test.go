package confine

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/socketref"
)

func TestRefusalFeedMarksOwnSocketRawPathRefusal(t *testing.T) {
	const sockPath = "/tmp/scratch/app.sock"
	wantRef, _ := SocketEndpointReferences(sockPath)
	feed := &refusalFeed{
		witness: WitnessKernel,
		keys:    map[refusalIdentity]int{},
	}
	feed.setOwnSockets([]OwnSocket{{Path: sockPath}})
	feed.record(kernelRefusal{
		Operation: "network-outbound",
		Target:    sockPath,
		Process:   "curl",
		Count:     1,
	})
	snap := feed.snapshot()
	if len(snap.Refusals) != 1 {
		t.Fatalf("refusals = %+v, want 1", snap.Refusals)
	}
	got := snap.Refusals[0]
	if got.Recovery != RecoverSocketPath || !got.OwnSocketReferenceAvailable || got.OwnSocketReference != wantRef {
		t.Fatalf("got refusal = %+v, want OwnSocketReferenceAvailable=true OwnSocketReference=%q", got, wantRef)
	}

	// Peer refusal is recorded separately with its typed reason and does not claim own-socket availability.
	feed.recordOwnSocketPeerRefusal(sockPath, socketref.PeerRefusalNotOwned)
	snap = feed.snapshot()
	if len(snap.Refusals) != 2 {
		t.Fatalf("refusals after peer refusal = %+v, want 2", snap.Refusals)
	}
	peer := snap.Refusals[1]
	if peer.PeerRefusal != socketref.PeerRefusalNotOwned || peer.OwnSocketReferenceAvailable {
		t.Fatalf("peer refusal = %+v, want PeerRefusalNotOwned without OwnSocketReferenceAvailable", peer)
	}
}

func TestOwnSocketsDoNotCountAgainstMaxSocketGrants(t *testing.T) {
	c := Confinement{
		OwnSockets: make([]OwnSocket, MaxSocketGrants+1),
	}
	for i := range c.OwnSockets {
		c.OwnSockets[i] = OwnSocket{Path: "/tmp/scratch/s-" + string(rune('a'+i)) + ".sock"}
	}
	validated, err := validateProfileInputs(c)
	if err != nil {
		t.Fatalf("validateProfileInputs with %d own sockets failed: %v", len(c.OwnSockets), err)
	}
	if len(validated.OwnSockets) != MaxSocketGrants+1 || len(validated.SocketGrants) != 0 {
		t.Fatalf("validated OwnSockets=%d SocketGrants=%d", len(validated.OwnSockets), len(validated.SocketGrants))
	}
}

func TestSandboxRefusalsMergePreservesOwnSocketAndPeerRefusal(t *testing.T) {
	const sockPath = "/tmp/scratch/app.sock"
	wantRef, _ := SocketEndpointReferences(sockPath)
	a := SandboxRefusals{
		Witness: WitnessKernel,
		Refusals: []SandboxRefusal{{
			Operation:                   "network-outbound",
			Target:                      sockPath,
			Count:                       1,
			Recovery:                    RecoverSocketPath,
			Grant:                       sockPath,
			OwnSocketReferenceAvailable: true,
			OwnSocketReference:          wantRef,
		}},
	}
	b := SandboxRefusals{
		Witness: WitnessKernel,
		Refusals: []SandboxRefusal{{
			Operation:   "network-outbound",
			Target:      sockPath,
			Count:       1,
			Recovery:    RecoverSocketPath,
			Grant:       sockPath,
			PeerRefusal: socketref.PeerRefusalNotOwned,
		}},
	}
	merged := a.Merge(b)
	if len(merged.Refusals) != 2 {
		t.Fatalf("merged = %+v, want 2 distinct refusals", merged.Refusals)
	}
	if !slices.ContainsFunc(merged.Refusals, func(r SandboxRefusal) bool { return r.OwnSocketReferenceAvailable && r.OwnSocketReference == wantRef }) {
		t.Fatalf("merged lost own socket reference fact: %+v", merged.Refusals)
	}
	if !slices.ContainsFunc(merged.Refusals, func(r SandboxRefusal) bool { return r.PeerRefusal == socketref.PeerRefusalNotOwned }) {
		t.Fatalf("merged lost peer refusal reason: %+v", merged.Refusals)
	}
}
