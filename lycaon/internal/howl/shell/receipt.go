package shell

import (
	"context"
	"encoding/json"
	"errors"
)

func (s *workspaceStore) inputGenerations(deps proof) map[string]int64 {
	v := map[string]int64{}
	for _, id := range deps.roots(s.leases["main"].RootID) {
		v[id] = -1
	}
	for alias, l := range s.leases {
		if _, used := v[l.RootID]; used {
			v[l.RootID] = s.generations[alias]
		}
	}
	// Staged statements read their inputs before this connection opened.
	for id, generation := range s.stagedInputs {
		if current, used := v[id]; used && current < 0 {
			v[id] = generation
		}
	}
	return v
}
func (s *workspaceStore) receiptInputs() (string, error) {
	b, err := json.Marshal(s.inputGenerations(s.tx.deps))
	return string(b), err
}

func (s *workspaceStore) addReceiptInputs(deps proof, c Commit) error {
	var inputs map[string]*int64
	if err := json.Unmarshal([]byte(c.inputs), &inputs); err != nil {
		return fail(Recovery, "invalid receipt inputs")
	}
	if gen, ok := inputs[s.leases["main"].RootID]; !ok || gen == nil || *gen != c.Generation-1 {
		return fail(Recovery, "invalid receipt identity")
	}
	for id, g := range inputs {
		if id == "" || g == nil || *g < -1 {
			return fail(Recovery, "invalid receipt generation")
		}
		deps.add(Source{Root: id, Relation: "workspace"})
	}
	return nil
}

// Dropping a table removes its object proof, but its inputs still contributed
// to the size and modification time of the database.
func (s *workspaceStore) addHistory(ctx context.Context, deps proof) error {
	rows, err := s.c.QueryContext(ctx, "SELECT generation,inputs FROM main.howl_commits ORDER BY generation")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var generation int64
	for rows.Next() {
		var c Commit
		if err := rows.Scan(&c.Generation, &c.inputs); err != nil {
			return err
		}
		generation++
		if c.Generation != generation {
			return fail(Recovery, "invalid receipt sequence")
		}
		if err := s.addReceiptInputs(deps, c); err != nil {
			return err
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if generation != s.generations["main"] {
		return fail(Recovery, "incomplete receipt history")
	}
	return nil
}
