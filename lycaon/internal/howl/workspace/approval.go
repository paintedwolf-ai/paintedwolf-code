package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"maps"
	"slices"
	"strings"
	"sync"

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
	Table, Effect string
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
	if err := f.holds(e); err != nil {
		return err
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
// A peer that could not be read is an error, because the approval still waits.
func (f *Frame) currentPeers(ctx context.Context, c WriteChallenge, budget relation.Budget) (bool, error) {
	if len(c.peers) == 0 {
		return true, nil
	}
	if c.peerAuthority == "" || f.peerStamp(c.peers) != c.peerAuthority {
		return false, nil
	}
	err := f.Guard(ctx, slices.Sorted(maps.Keys(c.peers)), func() error { return nil })
	for _, e := range f.entries {
		if err != nil {
			break
		}
		generation, needed := c.peers[e.Key]
		if !needed || generation < 0 {
			continue
		}
		var in shell.Invocation
		if in, err = f.ReviewOperand(e, budget, false); err != nil {
			break
		}
		var meta shell.Metadata
		if meta, err = shell.Inspect(ctx, in); err == nil && generation != meta.Generation {
			return false, nil
		}
	}
	if Withdrawn(err) {
		return false, nil
	}
	return err == nil, err
}

// waiting lists the undecided challenges at one generation, before their peers
// are checked.
func (f *Frame) waiting(ctx context.Context, e Entry, generation int64) ([]WriteChallenge, error) {
	var items []WriteChallenge
	err := f.withWrites(ctx, e, nil, func(q *writeQueue) error {
		for _, c := range q.items {
			if c.authority == f.writeAuthority(e) && c.Generation == generation && !c.granted {
				c.Impacts = slices.Clone(c.Impacts)
				items = append(items, c)
			}
		}
		return nil
	})
	return items, err
}

func (f *Frame) PendingWrites(ctx context.Context, e Entry, generation int64, budget relation.Budget) ([]WriteChallenge, error) {
	items, err := f.waiting(ctx, e, generation)
	if err != nil {
		return nil, err
	}
	live := items[:0]
	keys := map[string]int64{}
	for _, c := range items {
		current, err := f.currentPeers(ctx, c, budget)
		if err != nil {
			return nil, err
		}
		if current {
			live = append(live, c)
			maps.Copy(keys, c.peers)
		}
	}
	if len(live) == 0 {
		return nil, nil
	}
	if err := f.withWrites(ctx, e, keys, func(*writeQueue) error { return nil }); err != nil {
		return nil, err
	}
	return live, nil
}

func (f *Frame) DecideWrite(ctx context.Context, e Entry, generation int64, id, digest string, allow bool, budget relation.Budget) (WriteChallenge, error) {
	var out WriteChallenge
	items, err := f.waiting(ctx, e, generation)
	if err != nil {
		return out, err
	}
	i := slices.IndexFunc(items, func(c WriteChallenge) bool { return c.ID == id && c.Digest == digest })
	if i < 0 {
		return out, ErrUnavailable
	}
	selected := items[i]
	current, err := f.currentPeers(ctx, selected, budget)
	if err != nil {
		return out, err
	}
	if !current {
		return out, ErrUnavailable
	}
	err = f.withWrites(ctx, e, selected.peers, func(q *writeQueue) error {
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
// stdin), typed parameters and the pre-write generation. A prefix is eligible
// to retry only if a later challenge rolled back the entire transaction.
type WriteGate struct {
	frame   *Frame
	entry   Entry
	chain   string
	claimed []WriteChallenge
	stopped bool
}

func (f *Frame) WriteGate(e Entry, args []string) *WriteGate {
	return &WriteGate{frame: f, entry: e, chain: opaque(args...)}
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
			Effect:        strings.Clone(effect),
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
	return f.withWrites(ctx, e, w.Peers, func(q *writeQueue) error {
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
			g.stopped = true
			return fmt.Errorf("%w: %w", ErrUnavailable, shell.ErrReviewPending)
		}
		var nonce [32]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return ErrUnavailable
		}
		q.add(WriteChallenge{ID: hex.EncodeToString(nonce[:]), Digest: digest, Parameters: len(w.Parameters), Impacts: impacts, Review: reviewCopy, key: e.Key, authority: authority, actor: f.area.scope.Principal, Generation: w.Generation, peers: maps.Clone(w.Peers), peerAuthority: peerAuthority})
		g.stopped = true
		return fmt.Errorf("%w: %w", ErrUnavailable, shell.ErrReviewPending)
	})
}

func (q *writeQueue) add(c WriteChallenge) {
	if len(q.items) >= 32 {
		q.items = q.items[1:]
	}
	q.items = append(q.items, c)
}

// Challenged reports whether the gate observed or posted a challenge,
// not whether it is still pending when the rejection is delivered.
func (g *WriteGate) Challenged() bool { return g.stopped }

func (g *WriteGate) Finish(ctx context.Context, result shell.Result, runErr error) {
	if !g.stopped || len(result.Commits) > 0 || shell.Kind(runErr) != shell.ReviewDenied {
		return
	}
	g.restore(ctx)
}

// restore returns grants this gate claimed for a change that never happened.
func (g *WriteGate) restore(ctx context.Context) {
	if len(g.claimed) == 0 {
		return
	}
	_ = g.frame.withWrites(ctx, g.entry, nil, func(q *writeQueue) error {
		for _, prior := range g.claimed {
			found := false
			for _, c := range q.items {
				if c.Digest == prior.Digest {
					found = true
					break
				}
			}
			if !found {
				q.add(prior)
			}
		}
		return nil
	})
	g.claimed = nil
}

// StagedGate admits the staged changes of one program, which may span
// databases. Every database is admitted before any is changed, so when one
// still needs a person, grants already claimed for the others go back.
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
		g = s.frame.WriteGate(e, []string{s.program})
		s.gates[e.Key] = g
	}
	err := g.Admit(ctx, w)
	if g.Challenged() {
		for _, claimed := range s.gates {
			claimed.restore(ctx)
		}
	}
	return err
}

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
			if e.Key == c.key && !e.root.ReadOnly && !e.root.Frozen && f.writeAuthority(e) == c.authority && f.peerStamp(c.peers) == c.peerAuthority {
				keep = append(keep, c)
				break
			}
		}
	}
	clear(q.items[len(keep):])
	q.items = keep
}
