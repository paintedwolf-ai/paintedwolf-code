package textutil

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestXargsHandoffWakesOnlyAnAvailableSelection(t *testing.T) {
	t.Run("closed input cannot wake capacity wait", func(t *testing.T) {
		h := newXargsHandoff(nil)
		first := make(chan struct{})
		release, err := h.block(t.Context(), nil, first)
		testutil.FailErr(t, "h.block failed", err)
		defer release()
		h.parsed()
		if h.dispatcherUnblock == nil {
			t.Fatal("closed disabled input cleared child wait")
		}
		h.childDone(first, false)
		if h.dispatcherUnblock != nil {
			t.Fatal("selected child completion did not wake dispatcher")
		}
	})
	t.Run("later child cannot wake ordered join", func(t *testing.T) {
		h := newXargsHandoff(nil)
		first, later := make(chan struct{}), make(chan struct{})
		release, err := h.block(t.Context(), nil, first)
		testutil.FailErr(t, "h.block failed", err)
		defer release()
		h.childDone(later, false)
		if h.dispatcherUnblock == nil {
			t.Fatal("unselected child cleared ordered wait")
		}
		h.childDone(first, false)
		if h.dispatcherUnblock != nil {
			t.Fatal("selected child completion did not wake dispatcher")
		}
	})
	t.Run("later stop prevents admission of selected input", func(t *testing.T) {
		h := newXargsHandoff(nil)
		first := make(chan struct{})
		release, err := h.block(t.Context(), h.next, first)
		testutil.FailErr(t, "wait for input or first child", err)
		defer release()
		h.childDone(make(chan struct{}), true)
		if h.dispatcherUnblock != nil {
			t.Fatal("stop failed to wake input selection")
		}
		h.childDone(first, true)
		if h.admit() {
			t.Fatal("selected input admitted after stop")
		}
	})
	t.Run("enabled input wakes dispatcher", func(t *testing.T) {
		h := newXargsHandoff(nil)
		release, err := h.block(t.Context(), h.next, nil)
		testutil.FailErr(t, "h.block failed", err)
		defer release()
		if err := h.publish(t.Context(), nil, xargsNext{}); err != nil {
			testutil.FailErr(t, "h.publish failed", err)
		}
		if h.dispatcherUnblock != nil {
			t.Fatal("queued enabled input did not wake dispatcher")
		}
	})
}
