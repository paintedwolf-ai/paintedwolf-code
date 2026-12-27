package shell

import "encoding/json"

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
	return v
}
func (s *workspaceStore) receiptInputs() (string, error) {
	b, err := json.Marshal(s.inputGenerations(s.tx.deps))
	return string(b), err
}
