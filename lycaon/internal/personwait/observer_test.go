package personwait

import (
	"context"
	"testing"
)

type countedWaits struct{ open, begun int }

func (c *countedWaits) BeginHumanWait() func() {
	c.open++
	c.begun++
	return func() { c.open-- }
}

// Work nested in other work holds both run times while a person decides.
func TestNestedObserversSeeTheSameWait(t *testing.T) {
	outer, inner := &countedWaits{}, &countedWaits{}
	ctx := WithObserver(WithObserver(context.Background(), outer), inner)
	end := Begin(ctx)
	if outer.open != 1 || inner.open != 1 {
		t.Fatalf("during the wait: outer %d, inner %d open", outer.open, inner.open)
	}
	end()
	if outer.open != 0 || inner.open != 0 || outer.begun != 1 || inner.begun != 1 {
		t.Fatalf("after the wait: outer %+v, inner %+v", outer, inner)
	}
}
