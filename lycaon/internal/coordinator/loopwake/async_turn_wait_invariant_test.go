package loopwake

import (
	"testing"
	"testing/synctest"
)

func TestConcurrentWaitersDrainRegisteredAsyncTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var turns HostTurns
		for _, session := range []string{"first", "second"} {
			first := turns.registerAsyncTurn("first", func() {})
			returned := make(chan struct{}, 2)
			for range cap(returned) {
				go func() {
					turns.WaitForAsyncTurns(t.Context())
					returned <- struct{}{}
				}()
			}
			synctest.Wait()
			second := turns.registerAsyncTurn(session, func() {})
			turns.finishAsyncTurn("first", first)
			synctest.Wait()
			if len(returned) != 0 {
				t.Fatal("a waiter returned with a registered turn outstanding")
			}
			turns.finishAsyncTurn(session, second)
			next := turns.registerAsyncTurn(session, func() {})
			synctest.Wait()
			if len(returned) != cap(returned) {
				t.Fatal("a waiter for the drained turns waited for a later admission")
			}
			turns.finishAsyncTurn(session, next)
		}
	})
}
