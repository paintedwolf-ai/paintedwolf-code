package workeroutcomes

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
)

type refusalList []inject.PeerRefusal

func (l refusalList) RecentForRoot(_ string, max int) []inject.PeerRefusal {
	return l[len(l)-min(len(l), max):]
}

// What peers were refused stays within one request's bounds however long the
// list or its lines are.
func TestPeerRefusalsStayWithinTheRequestBounds(t *testing.T) {
	for _, width := range []int{10, 700} {
		var list refusalList
		for i := range 20 {
			list = append(list, inject.PeerRefusal{Agent: "peer", Summary: fmt.Sprintf("%02d%s", i, strings.Repeat("x", width))})
		}
		notes := NewNotes(nil)
		notes.SetPeers(list)
		got := notes.PeerRefusals(t.Context(), "child")
		size := 0
		for _, refusal := range got {
			size += len(refusal.Summary)
		}
		if len(got) == 0 || len(got) > maxPeerRefusals || size > maxPeerRefusalBytes {
			t.Fatalf("width %d: %d refusals of %d bytes", width, len(got), size)
		}
	}
}
