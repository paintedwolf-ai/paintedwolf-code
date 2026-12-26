package shell

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

func quote(name string) string { return "\"" + strings.ReplaceAll(name, "\"", "\"\"") + "\"" }

func (s *session) admit(ctx context.Context, p *admit.Plan, deps proof) (Write, error) {
	if s.store.in.AdmitWrite == nil {
		return Write{}, fail(Admission, "missing analytical write admission")
	}
	all := proof{}
	all.merge(s.store.tx.deps)
	all.merge(deps)
	w := Write{
		Effects: map[string]schema.WriteEffect{},
		Sources: all.ordered(),
		SQL:     p.SQL, RootID: s.store.leases["main"].RootID, Generation: s.store.generations["main"],
		Parameters: map[string]any{}, PriorRows: map[string]int64{},
	}
	for _, name := range p.Params {
		w.Parameters[name] = s.bindings[name]
	}
	for o := range p.Writes {
		if o.DB != "main" {
			continue
		}
		w.Objects = append(w.Objects, o.Name)
		w.Effects[o.Name] = p.Effect(o, nil)
		var ddl string
		err := s.store.c.QueryRowContext(ctx, "SELECT sql FROM main.sqlite_schema WHERE type='table' AND name=? COLLATE NOCASE", o.Name).Scan(&ddl)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return Write{}, err
		}
		if ddl != "" {
			var n int64
			if err := s.store.c.QueryRowContext(ctx, "SELECT count(*) FROM main."+quote(o.Name)).Scan(&n); err != nil {
				return Write{}, err
			}
			w.PriorRows[o.Name] = n
			toks, _, err := sqlconn.Lex(s.store.c, ddl)
			if err != nil {
				return Write{}, err
			}
			w.Effects[o.Name] = p.Effect(o, toks)
			if n > 0 && w.Effects[o.Name].IsDestructive() {
				w.Destructive = true
			}
		}
	}
	slices.Sort(w.Objects)
	return w, s.approve(ctx, w)
}

func (s *session) approve(ctx context.Context, w Write) error {
	if s.store.in.AdmitWrite == nil {
		return fail(Admission, "missing analytical write admission")
	}
	deps := proof{}
	for _, src := range w.Sources {
		deps.add(src)
	}
	w.Prefix = s.prefix
	peers := s.store.inputGenerations(deps)
	for id, gen := range w.Peers {
		if _, exists := peers[id]; !exists {
			peers[id] = gen
		}
	}
	w.Peers = peers
	delete(w.Peers, s.store.leases["main"].RootID)
	for id, generation := range w.Peers {
		if generation < 0 {
			if err := s.store.leases["main"].Authorize(ctx, id); err != nil {
				return err
			}
		}
	}
	if err := s.store.authorize(ctx, deps); err != nil {
		return err
	}
	types := map[string]string{}
	for name, v := range w.Parameters {
		types[name] = fmt.Sprintf("%T", v)
	}
	normalized := w
	normalized.Sources = approvalSources(w.Sources)
	b, err := json.Marshal(struct {
		Write
		Types map[string]string
	}{normalized, types})
	if err != nil {
		return err
	}
	w.Digest = fmt.Sprintf("%x", sha256.Sum256(b))
	err = s.store.in.AdmitWrite(ctx, w)
	if kind := Kind(err); kind.IsUndecided() || kind == Stale || kind == ReviewRequired || kind == ReviewsFull || kind == BudgetExceeded {
		// The authority was not confirmed or a person decides. No one denied
		// this write.
		return err
	}
	return classify(ReviewDenied, err)
}

// Hash raw bytes rather than JSON strings for statement text. Even invalid
// UTF-8 must not alias another input. Include the alias-to-incarnation mapping
// at each step, before a later DETACH can erase it.
func (s *session) advancePrefix(kind, text string, sources []Source) error {
	type input struct {
		Root       string
		Generation int64
	}
	roots := make(map[string]input, len(s.store.leases))
	for alias, l := range s.store.leases {
		roots[alias] = input{l.RootID, s.store.generations[alias]}
	}
	data, err := json.Marshal(struct {
		Prior, Kind string
		Statement   [32]byte
		Inputs      map[string]input
		Sources     []Source
	}{s.prefix, kind, sha256.Sum256([]byte(text)), roots, approvalSources(sources)})
	if err != nil {
		return err
	}
	s.prefix = fmt.Sprintf("%x", sha256.Sum256(data))
	return nil
}

// The execution token is diagnostic provenance. Its observable values are
// already in the typed projection whenever the query reads them. Normalize
// only the approval input, preserving actual tokens in the host evidence.
func approvalSources(sources []Source) []Source {
	out := slices.Clone(sources)
	for i := range out {
		if out[i].Digest != "" {
			out[i].Snapshot = ""
		}
	}
	// Raw evidence is ordered by execution token. A new token may sort
	// before or after a saved snapshot from the same root and relation.
	// Sort the full normalized tuple without collapsing distinct proofs.
	slices.SortFunc(out, func(a, b Source) int {
		return slices.Compare([]string{a.Root, a.Snapshot, a.Relation, a.Reason, a.Digest}, []string{b.Root, b.Snapshot, b.Relation, b.Reason, b.Digest})
	})
	return out
}
