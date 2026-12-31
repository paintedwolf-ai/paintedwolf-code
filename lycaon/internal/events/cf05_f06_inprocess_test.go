package events

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func cf05F06RNG(idx int) *rand.Rand {
	sum := sha256.Sum256([]byte(fmt.Sprintf("20261127:F06:%d", idx)))
	return rand.New(rand.NewPCG(binary.BigEndian.Uint64(sum[0:8]), binary.BigEndian.Uint64(sum[8:16])))
}

func cf05F06Subscribers(hub *MemoryHub) int {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return len(hub.subscribers)
}

// TestCF05_F06_SubscribersAndContinuityGapsInProcess runs 400 deterministically seeded F06 instances
// (seed 20261127) covering 1–6 clients, 1–20 drops/reconnects, hidden surfaces (0 subscriptions/wakes),
// valid cursor replay, and replay-window eviction -> ErrReplayUnavailable.
func TestCF05_F06_SubscribersAndContinuityGapsInProcess(t *testing.T) {
	viewer := testutil.HostOwner()
	const instances = 400

	for i := 0; i < instances; i++ {
		rng := cf05F06RNG(i)
		clientCount := 1 + rng.IntN(6)
		dropCount := 1 + rng.IntN(20)
		switch i {
		case 0:
			clientCount, dropCount = 1, 1
		case instances - 1:
			clientCount, dropCount = 6, 20
		}

		hub := NewMemoryHub()
		projID := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)

		type clientState struct {
			ch     <-chan api.EventEnvelope
			unsub  func()
			cursor string
			wakes  int
		}
		clients := make([]*clientState, clientCount)
		for c := 0; c < clientCount; c++ {
			ch, unsub, err := hub.Subscribe(context.Background(), Subscription{Project: projID, Viewer: viewer})
			if err != nil {
				t.Fatalf("instance %d subscribe %d: %v", i, c, err)
			}
			clients[c] = &clientState{ch: ch, unsub: unsub}
		}

		if activeSubs := cf05F06Subscribers(hub); activeSubs != clientCount {
			t.Fatalf("instance %d active subscribers=%d want %d", i, activeSubs, clientCount)
		}

		// Publish an immediate-topic burst (DebounceImmediate) and verify exact wake count per client.
		burstLen := 1 + rng.IntN(4)
		for b := 0; b < burstLen; b++ {
			err := hub.Publish(context.Background(), api.EventTopicActivity, PublishKey{Project: projID}, map[string]any{"seq": b})
			if err != nil {
				t.Fatalf("instance %d publish: %v", i, err)
			}
		}
		for c, cs := range clients {
			for b := 0; b < burstLen; b++ {
				select {
				case env, ok := <-cs.ch:
					if !ok {
						t.Fatalf("instance %d client %d channel closed at burst %d", i, c, b)
					}
					var payload struct {
						Seq *int `json:"seq"`
					}
					testutil.FailErr(t, "decode burst payload", json.Unmarshal(env.Data, &payload))
					if payload.Seq == nil || *payload.Seq != b {
						t.Fatalf("instance %d client %d burst %d got payload %s", i, c, b, string(env.Data))
					}
					if env.Cursor == "" || env.Cursor == cs.cursor {
						t.Fatalf("instance %d client %d burst %d cursor did not advance: %q", i, c, b, env.Cursor)
					}
					cs.cursor = env.Cursor
					cs.wakes++
				default:
					t.Fatalf("instance %d client %d missing event %d of %d", i, c, b, burstLen)
				}
			}
			if cs.wakes != burstLen {
				t.Fatalf("instance %d client %d wakes=%d want %d", i, c, cs.wakes, burstLen)
			}
		}

		// Drop and reconnect clients mid-burst using saved cursor.
		for d := 0; d < dropCount; d++ {
			victim := clients[d%clientCount]
			savedCursor := victim.cursor
			victim.unsub()

			// Hidden surface must NOT hold a subscription.
			if gotSubs := cf05F06Subscribers(hub); gotSubs != clientCount-1 {
				t.Fatalf("instance %d drop %d activeSubs=%d want %d", i, d, gotSubs, clientCount-1)
			}

			// Emit one event while victim is disconnected.
			if err := hub.Publish(context.Background(), api.EventTopicActivity, PublishKey{Project: projID}, map[string]any{"drop": d}); err != nil {
				t.Fatalf("instance %d publish during drop %d: %v", i, d, err)
			}
			// Drain survivors.
			for idx, cs := range clients {
				if idx == d%clientCount {
					continue
				}
				select {
				case env, ok := <-cs.ch:
					if !ok {
						t.Fatalf("instance %d survivor %d channel closed during drop %d", i, idx, d)
					}
					var payload struct {
						Drop *int `json:"drop"`
					}
					testutil.FailErr(t, "decode survivor payload", json.Unmarshal(env.Data, &payload))
					if payload.Drop == nil || *payload.Drop != d {
						t.Fatalf("instance %d survivor %d drop %d got payload %s", i, idx, d, string(env.Data))
					}
					if env.Cursor == "" || env.Cursor == cs.cursor {
						t.Fatalf("instance %d survivor %d drop %d cursor did not advance: %q", i, idx, d, env.Cursor)
					}
					cs.cursor = env.Cursor
					cs.wakes++
				default:
					t.Fatalf("instance %d survivor %d missed event during drop %d", i, idx, d)
				}
			}

			// Reconnect victim with savedCursor -> must replay exactly the 1 missed event.
			ch, unsub, err := hub.Subscribe(context.Background(), Subscription{Project: projID, Viewer: viewer, After: savedCursor})
			if err != nil {
				t.Fatalf("instance %d reconnect drop %d failed: %v", i, d, err)
			}
			victim.ch = ch
			victim.unsub = unsub
			select {
			case env, ok := <-victim.ch:
				if !ok {
					t.Fatalf("instance %d reconnected client channel closed on drop %d", i, d)
				}
				var payload struct {
					Drop *int `json:"drop"`
				}
				testutil.FailErr(t, "decode replayed payload", json.Unmarshal(env.Data, &payload))
				if payload.Drop == nil || *payload.Drop != d {
					t.Fatalf("instance %d reconnected client drop %d got payload %s (savedCursor=%q, env.Cursor=%q)", i, d, string(env.Data), savedCursor, env.Cursor)
				}
				if env.Cursor == "" || env.Cursor == savedCursor {
					t.Fatalf("instance %d reconnected client drop %d cursor did not progress past %q: got %q", i, d, savedCursor, env.Cursor)
				}
				victim.cursor = env.Cursor
				victim.wakes++
			default:
				t.Fatalf("instance %d reconnected client missed replayed event on drop %d", i, d)
			}
			select {
			case extra, ok := <-victim.ch:
				t.Fatalf("instance %d reconnected client drop %d had unexpected extra buffered event (ok=%v): %+v", i, d, ok, extra)
			default:
			}
		}

		// Verify stale/invalid cursor triggers ErrReplayUnavailable.
		if _, _, err := hub.Subscribe(context.Background(), Subscription{Project: projID, Viewer: viewer, After: "bad.cursor"}); !errors.Is(err, ErrReplayUnavailable) {
			t.Fatalf("instance %d invalid cursor err=%v want ErrReplayUnavailable", i, err)
		}

		// Teardown all clients -> 0 active subscriptions.
		for _, cs := range clients {
			cs.unsub()
		}
		if remaining := cf05F06Subscribers(hub); remaining != 0 {
			t.Fatalf("instance %d leaked %d subscriptions after close", i, remaining)
		}
	}
}

// A cursor older than what the hub still holds cannot be resumed.
func TestReplayEvictionMakesAnOldCursorUnavailable(t *testing.T) {
	viewer := testutil.HostOwner()
	hub := NewMemoryHub()
	projID := "00000000-0000-4000-8000-000000009999"
	ch, unsub, err := hub.Subscribe(context.Background(), Subscription{Project: projID, Viewer: viewer})
	if err != nil {
		t.Fatalf("eviction subscribe: %v", err)
	}
	if err := hub.Publish(context.Background(), api.EventTopicActivity, PublishKey{Project: projID}, map[string]any{"init": true}); err != nil {
		t.Fatalf("eviction init publish: %v", err)
	}
	oldCursor := (<-ch).Cursor
	unsub()
	for k := 0; k < ReplayCapacity+10; k++ {
		if err := hub.Publish(context.Background(), api.EventTopicActivity, PublishKey{Project: projID}, map[string]any{"k": k}); err != nil {
			t.Fatalf("eviction fill %d: %v", k, err)
		}
	}
	if _, _, err := hub.Subscribe(context.Background(), Subscription{Project: projID, Viewer: viewer, After: oldCursor}); !errors.Is(err, ErrReplayUnavailable) {
		t.Fatalf("evicted cursor err=%v want ErrReplayUnavailable", err)
	}
}
