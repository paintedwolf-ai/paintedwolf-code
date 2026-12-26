package workspace

import (
	"context"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/howl/shell"
)

type peerRegistry interface {
	WithPeer(context.Context, Registry, func(Inventory, Inventory) error) error
}

// Assignment binds both opaque actor views, one attachment and the exact
// ledger generations displayed at review. Guard is the host task owner's
// noninteractive assignment check held through the destination commit. Admit
// runs each check and the commit while the chat admits new work: a stop in
// progress refuses them. The copy between them does not hold up a stop, and
// ends when its caller leaves.
type Assignment struct {
	ID, Table, As, From, To                    string
	Project, SourceSession, DestinationSession string
	Input, Output                              int64
	Guard, Admit                               func(context.Context, func() error) error
}
type handoffGuard struct {
	peer       *Frame
	sourceKeys map[string]string
	registry   peerRegistry
	assignment Assignment
}

// Open and lease activation validate their owning frame. Delivery and
// publication must also hold the peer and assignment for a handoff.
func (b *broker) Guard(ctx context.Context, keys []string, publish func() error) error {
	pair := b.paired
	if pair == nil {
		return b.frame.Guard(ctx, keys, publish)
	}
	if len(keys) == 0 || publish == nil {
		return ErrUnavailable
	}
	source := make([]string, len(keys))
	for i, k := range keys {
		source[i] = pair.sourceKeys[k]
		if source[i] == "" {
			return ErrUnavailable
		}
	}
	return pair.assignment.Admit(ctx, func() error {
		return pair.registry.WithPeer(ctx, pair.peer.area.registry, func(dst, src Inventory) error {
			return b.frame.guard(ctx, dst, keys, func() error {
				return pair.peer.guard(ctx, src, source, func() error {
					return pair.assignment.Guard(ctx, publish)
				})
			})
		})
	})
}

// Handoff admits only one project, one owner directory and the same surviving
// attachment. A name spelling, label or guessed worker ID cannot select a peer.
func Handoff(ctx context.Context, from, to shell.Invocation, a Assignment) (shell.Result, error) {
	denied := shell.Result{Status: 1}
	src, ok := from.Broker.(*broker)
	dst, valid := to.Broker.(*broker)
	if !ok || !valid || src == nil || dst == nil || src.paired != nil || dst.paired != nil || a.Guard == nil || a.Admit == nil || a.ID == "" || a.From == "" || a.To == "" || a.Input < 0 || a.Output < 0 {
		return denied, ErrUnavailable
	}
	x, y := src.frame.area.scope, dst.frame.area.scope
	reg, ok := dst.frame.area.registry.(peerRegistry)
	if !ok || a.Project == "" || x.Project != a.Project || x.Principal == "" || y.Principal == "" || x.Principal == y.Principal || x.Principal != a.SourceSession || y.Principal != a.DestinationSession || x.Project != y.Project || x.Session != y.Session || x.Actor == y.Actor || src.frame.area.directory != dst.frame.area.directory || !dst.disk {
		return denied, ErrUnavailable
	}
	target := *dst
	target.paired = &handoffGuard{peer: src.frame, registry: reg, sourceKeys: map[string]string{}, assignment: a}
	h := shell.Handoff{Assignment: a.ID, SourceRoot: a.From, DestinationRoot: a.To, SourceGeneration: a.Input, DestinationGeneration: a.Output, Table: a.Table, As: a.As, Projection: map[string]string{}}
	byID := map[string]Entry{}
	for _, e := range src.frame.entries {
		byID[e.root.ID] = e
	}
	for _, e := range dst.frame.entries {
		if prior, ok := byID[e.root.ID]; ok {
			target.paired.sourceKeys[e.Key] = prior.Key
			h.Projection[prior.Key] = e.Key
		}
	}
	if target.paired.sourceKeys[a.To] != a.From || !src.matches(from.Args, a.From) || !dst.matches(to.Args, a.To) {
		return denied, ErrUnavailable
	}
	if err := target.Guard(ctx, []string{a.To}, func() error { return nil }); err != nil {
		return denied, err
	}
	to.Broker = &target
	copyPath, cleanupCopy, err := src.frame.area.directory.snapshotSource(ctx, a.From)
	if err != nil {
		return denied, err
	}
	defer cleanupCopy()
	if copyPath != "" {
		copied := *src
		copied.copyOf = map[string]string{a.From: copyPath}
		from.Broker = &copied
	}
	return shell.CopyInvestigation(ctx, from, to, h)
}

func (b *broker) matches(args []string, key string) bool {
	if len(args) != 1 {
		return false
	}
	for _, e := range b.frame.entries {
		if e.Key == key {
			return args[0] == filepath.Join(b.dir, e.Name)
		}
	}
	return false
}
