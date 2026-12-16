package promptcache

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

// wireEstimatorTolerance is how far below the compaction trigger a send's
// four-characters-per-token wire size may sit and still count as the crossing
// that admits an adoption: the host decides on its own token estimate, which
// the wire proxy approximates within a quarter.
const wireEstimatorTolerance = 0.25

// hostSend is one session send as the loopback provider received it, with the
// session's durable compaction generation read when it arrived.
type hostSend struct {
	boot       int
	session    string
	generation int
	tokens     int
	header     http.Header
	raw        []byte
}

// hostSendLedger records every session send of a host matrix cell so the
// adoption (P3) and append-only (P4) properties are judged from durable
// generations and the wire, with no predicted numbers.
type hostSendLedger struct {
	mu       sync.Mutex
	harness  *wiring.Harness
	boot     int
	triggers map[string]int
	sends    []hostSend
	errs     []string
	parse    func(raw []byte, header http.Header) (*promptcachesim.ParsedRequest, error)
}

func newHostSendLedger(parse func(raw []byte, header http.Header) (*promptcachesim.ParsedRequest, error)) *hostSendLedger {
	return &hostSendLedger{triggers: map[string]int{}, parse: parse}
}

// bind points the ledger at the boot now serving the cell.
func (l *hostSendLedger) bind(h *wiring.Harness) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.harness != h {
		l.harness = h
		l.boot++
	}
}

// observe records a send that carries session history. Utility calls are
// one-shot and carry none.
func (l *hostSendLedger) observe(ctx context.Context, prod modelcall.SessionProducerKind, sessID string, header http.Header, raw []byte) {
	if prod != modelcall.ProducerCoordinator && prod != modelcall.ProducerWorker {
		return
	}
	l.mu.Lock()
	h, boot := l.harness, l.boot
	l.mu.Unlock()
	if h == nil || sessID == "" {
		l.fail("send for session %q arrived before any boot was bound", sessID)
		return
	}
	sess, err := h.Store.Sessions.Get(ctx, sessID)
	if err != nil {
		l.fail("load session %s for its compaction generation: %v", sessID, err)
		return
	}
	trigger := h.Sessions.Manager.Limits.Compaction(ctx, sess).CompactionTriggerTokens()
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.triggers[sessID]; !ok {
		l.triggers[sessID] = trigger
	}
	l.sends = append(l.sends, hostSend{boot: boot, session: sessID, generation: sess.CompactionGeneration,
		tokens: max(1, len(raw)/4), header: header.Clone(), raw: append([]byte(nil), raw...)})
}

func (l *hostSendLedger) fail(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, fmt.Sprintf(format, args...))
}

// check asserts P3 and P4 over every session the cell sent for.
//
// A send's wire reflects a generation no older than the one durable at the
// previous send's arrival and no newer than the one durable at its own, since
// each send is built after the previous response. So an adoption observed at
// send i was built into some send from i-1 on, and a pair of sends shares one
// generation when the generation held across the pair and the send before it.
func (l *hostSendLedger) check(t *testing.T, cellID string) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.errs {
		t.Errorf("%s: %s", cellID, e)
	}
	bySession := map[string][]hostSend{}
	var order []string
	for _, s := range l.sends {
		if _, ok := bySession[s.session]; !ok {
			order = append(order, s.session)
		}
		bySession[s.session] = append(bySession[s.session], s)
	}
	for _, sessID := range order {
		sends := bySession[sessID]
		l.checkAdoptions(t, cellID, sessID, sends)
		l.checkAppendOnly(t, cellID, sessID, sends)
	}
}

// checkAdoptions is P3: each adoption follows its own wire-measured crossing
// of the session's compaction trigger, and no two adoptions share one.
func (l *hostSendLedger) checkAdoptions(t *testing.T, cellID, sessID string, sends []hostSend) {
	t.Helper()
	trigger := l.triggers[sessID]
	threshold := int(float64(trigger) * (1 - wireEstimatorTolerance))
	lastCrossing, lastAdoption := -1, 0
	for i := 1; i < len(sends); i++ {
		adopted := sends[i].generation - sends[i-1].generation
		if adopted < 0 {
			t.Errorf("%s session %s: compaction generation fell from %d to %d at send %d", cellID, sessID, sends[i-1].generation, sends[i].generation, i)
			continue
		}
		for ; adopted > 0; adopted-- {
			crossing := -1
			for j := max(lastAdoption, lastCrossing+1); j < i; j++ {
				if trigger > 0 && sends[j].tokens >= threshold {
					crossing = j
					break
				}
			}
			if crossing < 0 {
				t.Errorf("%s session %s: adoption to generation %d at send %d has no send since send %d at or near the %d-token trigger",
					cellID, sessID, sends[i].generation, i, max(lastAdoption, lastCrossing+1), trigger)
				break
			}
			lastCrossing = crossing
		}
		if sends[i].generation != sends[i-1].generation {
			lastAdoption = i - 1
		}
	}
}

// checkAppendOnly is P4: between two sends of one boot with no durable cut,
// the later request keeps every position of the earlier one but its final,
// volatile position, in order.
func (l *hostSendLedger) checkAppendOnly(t *testing.T, cellID, sessID string, sends []hostSend) {
	t.Helper()
	for i := 1; i+1 < len(sends); i++ {
		prev, cur, next := sends[i-1], sends[i], sends[i+1]
		if prev.boot != next.boot || prev.generation != next.generation {
			continue
		}
		a, err := l.parse(cur.raw, cur.header)
		if err != nil {
			t.Errorf("%s session %s send %d: parse: %v", cellID, sessID, i, err)
			continue
		}
		b, err := l.parse(next.raw, next.header)
		if err != nil {
			t.Errorf("%s session %s send %d: parse: %v", cellID, sessID, i+1, err)
			continue
		}
		stable := len(a.Positions) - 1
		if len(b.Positions) < stable {
			t.Errorf("%s session %s: send %d has %d positions, fewer than the %d stable positions of send %d with no durable cut",
				cellID, sessID, i+1, len(b.Positions), stable, i)
			continue
		}
		for k := range stable {
			pa, pb := a.Positions[k], b.Positions[k]
			if pa.FramingKey != pb.FramingKey || pa.ContentHash != pb.ContentHash {
				t.Errorf("%s session %s: send %d rewrites position %d (%s) of send %d with no durable cut",
					cellID, sessID, i+1, k, pa.FramingKey, i)
				break
			}
		}
	}
}
