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
// noninteractive assignment check held through the destination commit.
type Assignment struct {
	ID, Table, As, From, To                    string
	Project, SourceSession, DestinationSession string
	Input, Output                              int64
	Guard                                      func(context.Context, func() error) error
}
type handoffBroker struct {
	*broker
	peer       *broker
	sourceKeys map[string]string
	registry   peerRegistry
	assignment Assignment
}

func (b *handoffBroker) Guard(ctx context.Context, keys []string, publish func() error) error {
	if len(keys) == 0 || publish == nil {
		return ErrUnavailable
	}
	source := make([]string, len(keys))
	for i, k := range keys {
		source[i] = b.sourceKeys[k]
		if source[i] == "" {
			return ErrUnavailable
		}
	}
	return b.registry.WithPeer(ctx, b.peer.area.registry, func(dst, src Inventory) error {
		return b.Frame.guard(ctx, dst, keys, func() error {
			return b.peer.Frame.guard(ctx, src, source, func() error {
				return b.assignment.Guard(ctx, publish)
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
	if !ok || !valid || src == nil || dst == nil || a.Guard == nil || a.ID == "" || a.From == "" || a.To == "" || a.Input < 0 || a.Output < 0 {
		return denied, ErrUnavailable
	}
	x, y := src.area.scope, dst.area.scope
	reg, ok := dst.area.registry.(peerRegistry)
	if !ok || a.Project == "" || x.Project != a.Project || x.Principal == "" || y.Principal == "" || x.Principal == y.Principal || x.Principal != a.SourceSession || y.Principal != a.DestinationSession || x.Project != y.Project || x.Session != y.Session || x.Actor == y.Actor || src.area.directory != dst.area.directory || !dst.disk {
		return denied, ErrUnavailable
	}
	paired := &handoffBroker{broker: dst, peer: src, registry: reg, sourceKeys: map[string]string{}, assignment: a}
	h := shell.Handoff{Assignment: a.ID, SourceRoot: a.From, DestinationRoot: a.To, SourceGeneration: a.Input, DestinationGeneration: a.Output, Table: a.Table, As: a.As, Projection: map[string]string{}}
	byID := map[string]Entry{}
	for _, e := range src.entries {
		byID[e.root.ID] = e
	}
	for _, e := range dst.entries {
		if prior, ok := byID[e.root.ID]; ok {
			paired.sourceKeys[e.Key] = prior.Key
			h.Projection[prior.Key] = e.Key
		}
	}
	if paired.sourceKeys[a.To] != a.From || !src.matches(from.Args, a.From) || !dst.matches(to.Args, a.To) {
		return denied, ErrUnavailable
	}
	if err := paired.Guard(ctx, []string{a.To}, func() error { return nil }); err != nil {
		return denied, err
	}
	to.Broker = paired
	return shell.CopyInvestigation(ctx, from, to, h)
}

func (b *broker) matches(args []string, key string) bool {
	if len(args) != 1 {
		return false
	}
	for _, e := range b.entries {
		if e.Key == key {
			return args[0] == filepath.Join(b.dir, e.Name)
		}
	}
	return false
}
