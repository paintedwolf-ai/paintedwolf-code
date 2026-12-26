package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
)

// Destructive changes never wait for a person with a SQLite transaction open.
// The person may authorize a single exact retry. Restart and directory removal
// drop the bounded pending queue and all grants.
type WriteChallenge struct {
	ID, Digest            string
	Parameters            int
	Impacts               []WriteImpact
	Review                *shell.StagedReviewRecord
	Generation            int64
	key, actor, authority string
	granted               bool
	peers                 map[string]int64
	peerAuthority         string
}

// WriteImpact is the entire table-level projection presented for review.
// SQL, literals, parameter names and values remain solely in the command.
type WriteImpact struct {
	Table         string
	Effect        schema.WriteEffect
	Rows          int64
	ResultingRows int64
}

type writeQueue struct {
	mu    sync.Mutex
	items []WriteChallenge
}

// writeAuthority names what an approval was given for. An unrelated change to
// the project's folders does not void it; a change to this one does, because
// the registry advances the root's own authority.
func (f *Frame) writeAuthority(e Entry) string {
	return opaque(e.Key, e.root.Authority, f.Namespace(), e.Name)
}

func (f *Frame) withWrites(ctx context.Context, e Entry, peers map[string]int64, fn func(*writeQueue) error) error {
	if f == nil || f.area.directory == nil || e.root.ReadOnly {
		return ErrUnavailable
	}
	if current, err := f.Lookup(e.Name); err != nil {
		return err
	} else if current != e {
		return ErrStale
	}
	keys := append(slices.Sorted(maps.Keys(peers)), e.Key)
	return f.Guard(ctx, keys, func() error {
		q := &f.area.directory.writes
		q.mu.Lock()
		defer q.mu.Unlock()
		return fn(q)
	})
}

func (f *Frame) peerStamp(peers map[string]int64) string {
	stamp := ""
	for _, key := range slices.Sorted(maps.Keys(peers)) {
		found := false
		for _, e := range f.entries {
			if e.Key == key && !e.root.Frozen {
				stamp = opaque(stamp, f.writeAuthority(e), fmt.Sprint(peers[key]))
				found = true
				break
			}
		}
		if !found {
			return ""
		}
	}
	return stamp
}

// No SQLite access while holding a queue or registry lock. Reopen peers in
// read-only mode, revalidate their saved dependencies and compare the exact
// generations. Historical-only inputs still require current root authority.
// An error means an input could not be read, so the challenge may still hold.
func (f *Frame) currentPeers(ctx context.Context, c WriteChallenge, budget relation.Budget) (bool, error) {
	if len(c.peers) == 0 {
		return true, nil
	}
	if c.peerAuthority == "" || f.peerStamp(c.peers) != c.peerAuthority {
		return false, nil
	}
	if err := f.Guard(ctx, slices.Sorted(maps.Keys(c.peers)), func() error { return nil }); err != nil {
		return false, peerFailure(err)
	}
	for _, e := range f.entries {
		generation, needed := c.peers[e.Key]
		if !needed || generation < 0 {
			continue
		}
		in, err := f.ReviewOperand(e, budget, false)
		if err != nil {
			return false, peerFailure(err)
		}
		meta, err := shell.Inspect(ctx, in)
		if err != nil {
			return false, peerFailure(err)
		}
		if generation != meta.Generation {
			return false, nil
		}
	}
	return true, nil
}

// peerFailure keeps a failure to read an input apart from an answer that the
// input is gone, and from the state of the database being written.
func peerFailure(err error) error {
	switch kind := shell.Kind(err); {
	case kind == shell.UnknownObject || kind == shell.UnknownName || kind == shell.Stale:
		return nil
	case kind == shell.Interrupted:
		return err
	}
	return fmt.Errorf("%w: write input: %w", ErrUnreadable, err)
}

// PendingWrites returns every challenge a person may decide. With an error the
// returned challenges remain valid, and others could not be checked.
func (f *Frame) PendingWrites(ctx context.Context, e Entry, generation int64, budget relation.Budget) ([]WriteChallenge, error) {
	return f.pendingWrites(ctx, e, generation, budget, func(WriteChallenge) bool { return true })
}

func (f *Frame) pendingWrites(ctx context.Context, e Entry, generation int64, budget relation.Budget, wanted func(WriteChallenge) bool) ([]WriteChallenge, error) {
	var items []WriteChallenge
	err := f.withWrites(ctx, e, nil, func(q *writeQueue) error {
		for _, c := range q.items {
			if c.authority == f.writeAuthority(e) && c.Generation == generation && !c.granted && wanted(c) {
				c.Impacts = slices.Clone(c.Impacts)
				items = append(items, c)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	live := items[:0]
	keys := map[string]int64{}
	var unread error
	for _, c := range items {
		current, err := f.currentPeers(ctx, c, budget)
		if shell.Kind(err) == shell.Interrupted {
			return nil, err
		}
		unread = errors.Join(unread, err)
		if current {
			live = append(live, c)
			maps.Copy(keys, c.peers)
		}
	}
	if len(live) == 0 {
		return nil, unread
	}
	if err := f.withWrites(ctx, e, keys, func(*writeQueue) error { return nil }); err != nil {
		return nil, err
	}
	return live, unread
}

func (f *Frame) DecideWrite(ctx context.Context, e Entry, generation int64, id, digest string, allow bool, budget relation.Budget) (WriteChallenge, error) {
	var out WriteChallenge
	live, err := f.pendingWrites(ctx, e, generation, budget, func(c WriteChallenge) bool { return c.ID == id && c.Digest == digest })
	if err != nil {
		return out, err
	}
	if len(live) == 0 {
		return out, ErrUnavailable
	}
	err = f.withWrites(ctx, e, live[0].peers, func(q *writeQueue) error {
		for i, c := range q.items {
			if c.authority != f.writeAuthority(e) || c.Generation != generation || c.ID != id || c.Digest != digest || c.granted {
				continue
			}
			out = c
			out.Impacts = slices.Clone(c.Impacts)
			if allow {
				q.items[i].granted = true
			} else {
				q.items = append(q.items[:i], q.items[i+1:]...)
			}
			return nil
		}
		return ErrUnavailable
	})
	return out, err
}

// One gate per shell invocation. Bind to argv, ordered writes (including
// stdin), typed parameters and the pre-write generation.
type WriteGate struct {
	frame   *Frame
	entry   Entry
	budget  relation.Budget
	chain   string
	claimed []WriteChallenge
}

// WriteGate reads the databases that waiting changes depend on within budget.
func (f *Frame) WriteGate(e Entry, args []string, budget relation.Budget) *WriteGate {
	return &WriteGate{frame: f, entry: e, budget: budget, chain: opaque(args...)}
}

func (g *WriteGate) Admit(ctx context.Context, w shell.Write) error {
	if w.Digest == "" || w.RootID != g.entry.Key {
		return ErrUnavailable
	}
	g.chain = opaque(g.chain, w.Digest)
	if !w.Destructive {
		return nil
	}
	if len(w.Peers) > 32 || len(w.Objects) > 64 {
		return fmt.Errorf("%w: %w", ErrUnavailable, shell.ErrReviewLimit)
	}
	peerAuthority := g.frame.peerStamp(w.Peers)
	if len(w.Peers) > 0 && peerAuthority == "" {
		return ErrUnavailable
	}
	if len(w.Objects) == 0 {
		return ErrUnavailable
	}
	impacts := make([]WriteImpact, 0, len(w.Objects))
	display := 0
	for _, name := range w.Objects {
		effect := w.Effects[name]
		if effect == "" {
			return ErrUnavailable
		}
		display += len(name) + len(effect)
		if display > 8192 {
			return fmt.Errorf("%w: %w", ErrUnavailable, shell.ErrReviewLimit)
		}
		impacts = append(impacts, WriteImpact{
			Table:         strings.Clone(name),
			Effect:        effect,
			Rows:          w.PriorRows[name],
			ResultingRows: w.ResultingRows[name],
		})
	}
	var reviewCopy *shell.StagedReviewRecord
	if w.Review != nil {
		cp := *w.Review
		reviewCopy = &cp
	}
	f, e := g.frame, g.entry
	admit := func(q *writeQueue) error {
		authority := f.writeAuthority(e)
		digest := opaque(authority, peerAuthority, g.chain)
		for i, c := range q.items {
			if c.Digest != digest {
				continue
			}
			if c.granted {
				g.claimed = append(g.claimed, c)
				q.items = append(q.items[:i], q.items[i+1:]...)
				return nil
			}
			return ErrReviewRequired
		}
		var nonce [32]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return ErrUnavailable
		}
		if err := q.add(WriteChallenge{ID: hex.EncodeToString(nonce[:]), Digest: digest, Parameters: len(w.Parameters), Impacts: impacts, Review: reviewCopy, key: e.Key, authority: authority, actor: f.area.scope.Principal, Generation: w.Generation, peers: maps.Clone(w.Peers), peerAuthority: peerAuthority}); err != nil {
			return err
		}
		return ErrReviewRequired
	}
	err := f.withWrites(ctx, e, w.Peers, admit)
	if !errors.Is(err, ErrReviewsFull) {
		return err
	}
	if err := f.forgetOutdated(ctx, e, g.budget); err != nil {
		return err
	}
	return f.withWrites(ctx, e, w.Peers, admit)
}

// maxWriteChallenges bounds what one database asks a person at a time.
const maxWriteChallenges = 32

// add queues a change for review. Changes to an earlier generation can no
// longer happen and make room, and an approved one waits for nobody. One that a
// person can still decide never gives way.
func (q *writeQueue) add(c WriteChallenge) error {
	q.items = slices.DeleteFunc(q.items, func(old WriteChallenge) bool { return old.key == c.key && old.Generation < c.Generation })
	waiting := 0
	for _, old := range q.items {
		if old.key == c.key && !old.granted {
			waiting++
		}
	}
	if waiting >= maxWriteChallenges {
		return ErrReviewsFull
	}
	q.items = append(q.items, c)
	return nil
}

// forgetOutdated drops the waiting changes whose other databases moved on. Those
// can no longer happen. One whose databases could not be read stays.
func (f *Frame) forgetOutdated(ctx context.Context, e Entry, budget relation.Budget) error {
	var waiting []WriteChallenge
	if err := f.withWrites(ctx, e, nil, func(q *writeQueue) error {
		for _, c := range q.items {
			if c.key == e.Key && !c.granted {
				waiting = append(waiting, c)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	outdated := map[string]bool{}
	for _, c := range waiting {
		current, err := f.currentPeers(ctx, c, budget)
		if shell.Kind(err) == shell.Interrupted {
			return err
		}
		outdated[c.ID] = err == nil && !current
	}
	return f.withWrites(ctx, e, nil, func(q *writeQueue) error {
		q.items = slices.DeleteFunc(q.items, func(c WriteChallenge) bool { return outdated[c.ID] })
		return nil
	})
}

// Finish gives back the approvals of a run that saved nothing. An approval
// covers one saved change, and its digest still allows no other. Without a
// known outcome it stays spent.
func (g *WriteGate) Finish(ctx context.Context, result shell.Result, runErr error) {
	if len(result.Commits) > 0 || shell.Kind(runErr) == shell.Uncertain {
		return
	}
	g.restore(context.WithoutCancel(ctx))
}

func (g *WriteGate) restore(ctx context.Context) {
	if len(g.claimed) == 0 {
		return
	}
	_ = g.frame.withWrites(context.WithoutCancel(ctx), g.entry, nil, func(q *writeQueue) error {
		for _, prior := range g.claimed {
			q.items = append(slices.DeleteFunc(q.items, func(c WriteChallenge) bool { return c.Digest == prior.Digest }), prior)
		}
		return nil
	})
	g.claimed = nil
}

// StagedGate admits the staged changes of one program, which may span
// databases. Every database is admitted before any is changed.
type StagedGate struct {
	frame   *Frame
	program string
	gates   map[string]*WriteGate
}

// StagedGate binds approvals to the program, the database and the exact
// change. The execution is not part of it: approving asks for the program to
// run again, and that run has a new one.
func (f *Frame) StagedGate(program string) *StagedGate {
	return &StagedGate{frame: f, program: program, gates: map[string]*WriteGate{}}
}

func (s *StagedGate) Admit(ctx context.Context, e Entry, w shell.Write) error {
	g := s.gates[e.Key]
	if g == nil {
		g = s.frame.WriteGate(e, []string{s.program}, nil)
		s.gates[e.Key] = g
	}
	return g.Admit(ctx, w)
}

// Restore gives every approval back. Call it when the program saves nothing.
func (s *StagedGate) Restore(ctx context.Context) {
	for _, g := range s.gates {
		g.restore(context.WithoutCancel(ctx))
	}
}

// refresh drops what the caller's present access no longer covers. While a
// database cannot be written, its changes keep waiting and approvals end.
func (q *writeQueue) refresh(f *Frame) {
	q.mu.Lock()
	defer q.mu.Unlock()
	keep := q.items[:0]
	for _, c := range q.items {
		if c.actor != f.area.scope.Principal {
			keep = append(keep, c)
			continue
		}
		for _, e := range f.entries {
			if e.Key != c.key || f.writeAuthority(e) != c.authority {
				continue
			}
			if e.root.ReadOnly || e.root.Frozen {
				if !c.granted {
					keep = append(keep, c)
				}
			} else if f.peerStamp(c.peers) == c.peerAuthority {
				keep = append(keep, c)
			}
			break
		}
	}
	clear(q.items[len(keep):])
	q.items = keep
}

// RootAuthority names what a write approval was given for: one naming of a
// root, its folder and the caller. The registry advances the epoch when a root
// is renamed or moved, and never reuses one.
type RootAuthority struct {
	Epoch       uint64
	Path, Actor string
}

func (a RootAuthority) String() string {
	return fmt.Sprintf("%d/%q/%q", a.Epoch, a.Path, a.Actor)
}
