package checkpoint

import "slices"

// loadLaneCheckpointChain walks parentID back through checkpoints published on
// this lane (same WorkerID), stopping at the lane's initial external parent
// checkpoints, and returns them oldest to newest.
func (s *Store) loadLaneCheckpointChain(parentID, workerID string) ([]Manifest, error) {
	seen := make(map[string]bool)
	var newestToOldest []Manifest
	cur := parentID
	for cur != "" {
		if seen[cur] {
			return nil, ErrInvalidManifest
		}
		seen[cur] = true
		m, err := s.LoadManifest(cur)
		if err != nil {
			return nil, err
		}
		if m.WorkerID != workerID {
			break
		}
		newestToOldest = append(newestToOldest, m)
		if len(m.ParentCheckpoints) == 0 {
			break
		}
		cur = m.ParentCheckpoints[0]
	}
	slices.Reverse(newestToOldest)
	return newestToOldest, nil
}
