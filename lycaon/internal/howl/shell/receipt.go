package shell

import (
	"context"
	"encoding/json"
	"errors"
)

// InputGenerations lists each consulted actor root. A negative generation
// identifies a historical dependency absent from the live attachments.
func (c Commit) InputGenerations() map[string]int64 {
	var out map[string]int64
	_ = json.Unmarshal([]byte(c.inputs), &out)
	return out
}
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

// Receipt checks an exact operation and reviewed request under current
// authority without opening a writer or attempting any SQL from the caller.
func Receipt(ctx context.Context, in Invocation) (out []Commit, err error) {
	if len(in.Args) != 1 || in.OperationID == "" || in.Binding == "" {
		return nil, fail(Admission, "missing receipt identity")
	}
	s, err := openWorkspace(ctx, in, in.Args[0], true)
	if err != nil {
		return nil, &diagnostic{err}
	}
	defer func() {
		if e := s.close(ctx); e != nil {
			err = &diagnostic{errors.Join(err, e)}
		}
	}()
	if err := s.checkDelivery(ctx); err != nil {
		var replay *AlreadyCommittedError
		if !errors.As(err, &replay) {
			return nil, &diagnostic{err}
		}
	}
	return s.result.Commits, nil
}
