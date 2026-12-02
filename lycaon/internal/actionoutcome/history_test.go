package actionoutcome

import (
	"errors"
	"testing"
	"testing/synctest"
)

func TestHistoryRetainsPendingAndRejectsTerminalChanges(t *testing.T) {
	h := NewHistory[int](1)
	for _, id := range []string{"pending", "first", "last"} {
		if !h.Open(id, 0) || h.Open(id, 1) {
			t.Fatal("duplicate registration", id)
		}
	}
	for _, id := range []string{"first", "last"} {
		if !h.Change(id, func(int) (int, bool) { return 2, true }) ||
			h.Change(id, func(int) (int, bool) { return 3, true }) {
			t.Fatal("terminal transition", id)
		}
	}
	if _, err := h.Await(t.Context(), "first"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("evicted record returned %v", err)
	}
	if got, err := h.Await(t.Context(), "last"); got != 2 || err != nil {
		t.Fatalf("retained outcome = %d, %v", got, err)
	}
	if len(h.Snapshot()) != 2 {
		t.Fatal("lost pending record")
	}
}

func TestHistorySettlesPendingWithoutRetiring(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := NewHistory[int](1)
		if !h.Open("retained", 0) ||
			!h.Change("retained", func(int) (int, bool) { return 1, true }) ||
			!h.Open("pending", 2) {
			t.Fatal("open retained and pending outcomes")
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, err := h.Await(t.Context(), "pending")
			if got != 3 || err != nil {
				t.Errorf("settled pending outcome = %d, %v", got, err)
			}
		}()
		synctest.Wait()
		h.settlePending(false, func(value int) int { return value + 1 })
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("settling pending history left its reader blocked")
		}
		if _, err := h.Await(t.Context(), "retained"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("previously retained outcome was not evicted: %v", err)
		}
		if got, err := h.Await(t.Context(), "pending"); got != 3 || err != nil {
			t.Fatalf("pending outcome was not retained after settlement: %d, %v", got, err)
		}
		if !h.Open("next", 4) {
			t.Fatal("outcome history refused new activity after settlement")
		}
	})
}
