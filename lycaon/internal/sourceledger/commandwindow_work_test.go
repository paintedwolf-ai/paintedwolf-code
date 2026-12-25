package sourceledger

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// heldInventory keeps each pass running until its context ends.
type heldInventory struct {
	commandsInventoryPort
	entered chan struct{}
	ended   atomic.Int32
}

func (h *heldInventory) EnsureInventory(ctx context.Context, _ InventoryRequest) error {
	h.entered <- struct{}{}
	<-ctx.Done()
	h.ended.Add(1)
	return ctx.Err()
}

func TestClosingEndsAWindowsBackgroundPasses(t *testing.T) {
	closes := map[string]func(context.Context, *Commands) error{
		"ledger":  func(ctx context.Context, commands *Commands) error { return commands.Close(ctx) },
		"project": func(ctx context.Context, commands *Commands) error { return commands.EndProjectPasses(ctx, "p1") },
	}
	passes := map[string]func(*testing.T, *Store, string, *heldInventory){
		"settling a closed window": func(t *testing.T, store *Store, root string, held *heldInventory) {
			window := openTestWindow(t, store, t.Context(), root, "make")
			store.Commands.inventory = held
			testutil.FailErr(t, "close command window", window.Close(t.Context()))
		},
		"ending a grace": func(t *testing.T, store *Store, root string, held *heldInventory) {
			_, release := programWindow(t, store, t.Context(), root)
			store.Commands.inventory = held
			release()
		},
		"moving a start": func(t *testing.T, store *Store, root string, held *heldInventory) {
			window, release := programWindow(t, store, t.Context(), root)
			release()
			awaitIdle(t, window)
			store.Commands.windowsMu.Lock()
			store.Commands.inventory = held
			store.Commands.windowsMu.Unlock()
			left, leave := context.WithCancel(t.Context())
			leave()
			if _, err := window.Hold(left); !errors.Is(err, context.Canceled) {
				t.Fatalf("hold whose caller left = %v, want context.Canceled", err)
			}
		},
	}
	for closer, closeOwner := range closes {
		for name, start := range passes {
			t.Run(closer+" while "+name, func(t *testing.T) {
				store, _, root := openLedgerOnDisk(t)
				repochangetest.Watch(t, root)
				t.Cleanup(func() { repochange.CloseRoot(root) })
				held := &heldInventory{commandsInventoryPort: store.Commands.inventory, entered: make(chan struct{}, 1)}
				start(t, store, root, held)
				testutil.Receive(t, "the pass starts", held.entered)
				testutil.FailErr(t, "close", closeOwner(t.Context(), store.Commands))
				if held.ended.Load() != 1 {
					t.Fatal("the pass was still running after the close")
				}
			})
		}
	}
}

// A turn waits for the pass of a window whose folder no watcher covers.
func TestStoppingEndsThePassACallerWaitsFor(t *testing.T) {
	for name, stop := range map[string]func(*Commands) error{
		"ledger":  func(commands *Commands) error { commands.Stop(); return nil },
		"project": func(commands *Commands) error { return commands.EndProjectPasses(t.Context(), "p1") },
	} {
		t.Run(name, func(t *testing.T) {
			store, _, root := openLedgerOnDisk(t)
			window := openTestWindow(t, store, t.Context(), root, "make")
			held := &heldInventory{commandsInventoryPort: store.Commands.inventory, entered: make(chan struct{}, 1)}
			store.Commands.inventory = held
			closed := make(chan error, 1)
			go func() { closed <- window.Close(context.WithoutCancel(t.Context())) }()
			testutil.Receive(t, "the pass starts", held.entered)
			testutil.FailErr(t, "stop", stop(store.Commands))
			if err := testutil.Receive(t, "the caller goes on", closed); !errors.Is(err, context.Canceled) {
				t.Fatalf("window whose pass was stopped = %v, want context.Canceled", err)
			}
			if held.ended.Load() != 1 || window.IsSettled() {
				t.Fatal("the pass was still running or the window reports complete")
			}
		})
	}
}

func TestAClosedLedgerStartsNoWindowPass(t *testing.T) {
	store, _, root := openLedgerOnDisk(t)
	repochangetest.Watch(t, root)
	t.Cleanup(func() { repochange.CloseRoot(root) })
	window := openTestWindow(t, store, t.Context(), root, "make")
	held := &heldInventory{commandsInventoryPort: store.Commands.inventory, entered: make(chan struct{}, 1)}
	store.Commands.inventory = held
	testutil.FailErr(t, "close ledger windows", store.Commands.Close(t.Context()))
	if err := window.Close(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("window closed after its ledger = %v, want context.Canceled", err)
	}
	testutil.AwaitClosed(t, "the window ends", window.Settled())
	if window.IsSettled() || len(held.entered) != 0 {
		t.Fatal("a closed ledger ran a pass or reported the window complete")
	}
}
